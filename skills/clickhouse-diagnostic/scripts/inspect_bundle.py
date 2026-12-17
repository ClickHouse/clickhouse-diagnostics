#!/usr/bin/env python3
"""inspect_bundle.py — deterministic first pass over a clickhouse-diagnostic bundle.

Usage:
    python3 inspect_bundle.py <clickhouse_diagnostic_*.tar.gz | extracted dir> [--json] [--extract-to DIR]
    (bundles collected before the rename are clickhouse_backup_*.tar.gz; both are read)

Standard library only. Reads the bundle from disk, never writes into it, never
talks to the network. Prints a coverage statement, an inventory and the health
checks that can be computed without SQL (see references/health-checks.md for
the full rule set the assistant applies on top of this).

Requires a bundle collected with the default `-output-format jsonl`; a `.native`
or `.tsv` bundle is refused rather than misread (see require_jsonl).

Exit code 0 even when findings are present; exit 2 only when the input cannot
be read (bad path, not a bundle, unsafe archive member, wrong output format).
"""
from __future__ import annotations

import argparse
import glob
import json
import os
import re
import sys
import tarfile
import tempfile
from collections import Counter
from datetime import datetime, timedelta

GIB = 1024 ** 3

ERROR_NAMES = {
    6: "CANNOT_PARSE_TEXT", 10: "NOT_FOUND_COLUMN_IN_BLOCK", 16: "NO_SUCH_COLUMN_IN_TABLE", 27: "CANNOT_PARSE_INPUT_ASSERTION_FAILED",
    32: "ATTEMPT_TO_READ_AFTER_EOF", 33: "CANNOT_READ_ALL_DATA", 36: "BAD_ARGUMENTS", 40: "CHECKSUM_DOESNT_MATCH",
    43: "ILLEGAL_TYPE_OF_ARGUMENT", 44: "ILLEGAL_COLUMN", 46: "UNKNOWN_FUNCTION", 47: "UNKNOWN_IDENTIFIER",
    48: "NOT_IMPLEMENTED", 49: "LOGICAL_ERROR", 53: "TYPE_MISMATCH", 57: "TABLE_ALREADY_EXISTS", 60: "UNKNOWN_TABLE",
    62: "SYNTAX_ERROR", 70: "CANNOT_CONVERT_TYPE", 76: "CANNOT_OPEN_FILE", 80: "INCORRECT_QUERY", 81: "UNKNOWN_DATABASE",
    107: "FILE_DOESNT_EXIST", 115: "UNKNOWN_SETTING", 117: "INCORRECT_DATA", 128: "TOO_LARGE_ARRAY_SIZE",
    139: "NO_ELEMENTS_IN_CONFIG", 156: "DICTIONARIES_WAS_NOT_LOADED", 158: "TOO_MANY_ROWS", 159: "TIMEOUT_EXCEEDED",
    160: "TOO_SLOW", 164: "READONLY", 173: "CANNOT_ALLOCATE_MEMORY", 184: "ILLEGAL_AGGREGATION", 192: "UNKNOWN_USER",
    193: "WRONG_PASSWORD", 195: "IP_ADDRESS_NOT_ALLOWED", 198: "DNS_ERROR", 201: "QUOTA_EXCEEDED",
    202: "TOO_MANY_SIMULTANEOUS_QUERIES", 203: "NO_FREE_CONNECTION", 204: "CANNOT_FSYNC", 209: "SOCKET_TIMEOUT",
    210: "NETWORK_ERROR", 224: "REPLICA_IS_ALREADY_ACTIVE", 225: "NO_ZOOKEEPER", 226: "NO_FILE_IN_DATA_PART",
    232: "NO_SUCH_DATA_PART", 233: "BAD_DATA_PART_NAME", 235: "DUPLICATE_DATA_PART", 236: "ABORTED",
    241: "MEMORY_LIMIT_EXCEEDED", 242: "TABLE_IS_READ_ONLY", 243: "NOT_ENOUGH_SPACE", 244: "UNEXPECTED_ZOOKEEPER_ERROR",
    246: "CORRUPTED_DATA", 252: "TOO_MANY_PARTS", 253: "REPLICA_ALREADY_EXISTS", 277: "INDEX_NOT_USED",
    279: "ALL_CONNECTION_TRIES_FAILED", 285: "TOO_FEW_LIVE_REPLICAS", 286: "UNSATISFIED_QUORUM_FOR_PREVIOUS_WRITE",
    290: "LIMIT_EXCEEDED", 306: "TOO_DEEP_RECURSION", 307: "TOO_MANY_BYTES", 308: "UNEXPECTED_NODE_IN_ZOOKEEPER",
    318: "INVALID_CONFIG_PARAMETER", 319: "UNKNOWN_STATUS_OF_INSERT", 341: "UNFINISHED", 344: "SUPPORT_IS_DISABLED",
    349: "CANNOT_INSERT_NULL_IN_ORDINARY_COLUMN", 359: "TABLE_SIZE_EXCEEDS_MAX_DROP_SIZE_LIMIT",
    373: "SESSION_IS_LOCKED", 384: "PART_IS_TEMPORARILY_LOCKED", 389: "INSERT_WAS_DEDUPLICATED",
    394: "QUERY_WAS_CANCELLED", 396: "TOO_MANY_ROWS_OR_BYTES", 439: "CANNOT_SCHEDULE_TASK", 452: "SETTING_CONSTRAINT_VIOLATION",
    460: "CANNOT_CREATE_TIMER", 472: "READONLY_SETTING", 497: "ACCESS_DENIED", 499: "S3_ERROR",
    507: "UNABLE_TO_SKIP_UNUSED_SHARDS", 516: "AUTHENTICATION_FAILED", 517: "CANNOT_ASSIGN_ALTER",
    519: "NO_REMOTE_SHARD_AVAILABLE", 574: "DISTRIBUTED_TOO_MANY_PENDING_BYTES", 692: "TOO_MANY_MUTATIONS",
    741: "TABLE_UUID_MISMATCH", 999: "KEEPER_EXCEPTION", 1000: "POCO_EXCEPTION", 1001: "STD_EXCEPTION",
    1002: "UNKNOWN_EXCEPTION", 395: "FUNCTION_THROW_IF_VALUE_IS_NON_ZERO", 84: "DIRECTORY_ALREADY_EXISTS",
    131: "TOO_LARGE_STRING_SIZE", 142: "NOT_FOUND_NODE", 174: "CYCLIC_ALIASES", 234: "NO_REPLICA_HAS_PART", 473: "DEADLOCK_AVOIDED",
    478: "UNKNOWN_POLICY",
}

SYSTEM_DBS = {"system", "INFORMATION_SCHEMA", "information_schema"}
TRUNC_HEADER = "### support-diagnostic: TRUNCATED"


# ----------------------------------------------------------------------------- helpers

for _code, _name in {
    57: "TABLE_ALREADY_EXISTS", 84: "DIRECTORY_ALREADY_EXISTS", 86: "RECEIVED_ERROR_FROM_REMOTE_IO_SERVER",
    107: "FILE_DOESNT_EXIST", 159: "TIMEOUT_EXCEEDED", 221: "NO_SUCH_INTERSERVER_IO_ENDPOINT",
    319: "UNKNOWN_STATUS_OF_INSERT", 499: "S3_ERROR", 504: "FILE_ALREADY_EXISTS",
    571: "DATABASE_REPLICATION_FAILED", 735: "QUERY_WAS_CANCELLED_BY_CLIENT",
}.items():
    ERROR_NAMES.setdefault(_code, _name)

ZK_HW_COL = "sum(ProfileEvent_ZooKeeperHardwareExceptions)"
ZK_TX_COL = "sum(ProfileEvent_ZooKeeperTransactions)"


def hour_key(v):
    d = parse_dt(v)
    return d.strftime("%Y-%m-%d %H:00") if d else None


def die(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    sys.exit(2)


def num(v):
    """Quoted UInt64/Int64 arrive as strings; convert without losing precision."""
    if isinstance(v, bool):
        return int(v)
    if isinstance(v, (int, float)):
        return v
    if isinstance(v, str):
        s = v.strip()
        if re.fullmatch(r"-?\d+", s):
            return int(s)
        try:
            return float(s)
        except ValueError:
            return None
    return None


def human(n) -> str:
    n = num(n)
    if n is None:
        return "?"
    for unit in ("B", "KiB", "MiB", "GiB", "TiB", "PiB"):
        if abs(n) < 1024 or unit == "PiB":
            return f"{n:.2f} {unit}" if unit != "B" else f"{int(n)} B"
        n /= 1024
    return str(n)


_DT_RE = re.compile(
    r"^(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}:\d{2})(?:\.\d{1,9})?(?:Z|[+-]\d{2}:?\d{2})?$"
)


def parse_dt(s):
    """Parse the timestamp shapes a bundle can contain into a naive datetime.

    Accepts ClickHouse DateTime / DateTime64 text (``2026-08-25 12:00:38``,
    ``2026-08-25 12:00:38.123456``) and RFC 3339 (``2026-08-25T12:00:38Z``,
    ``2026-08-25T12:00:38.5+02:00``). Fractional seconds and the zone suffix are
    dropped: the script only ever compares values from the same file, which
    share one zone, so spans and windows stay correct.
    """
    if not s or not isinstance(s, str):
        return None
    m = _DT_RE.match(s.strip())
    if not m:
        return None
    try:
        return datetime.strptime(f"{m.group(1)} {m.group(2)}", "%Y-%m-%d %H:%M:%S")
    except ValueError:
        return None


# Bundles collected with the Windows build before the separator fix name their
# entries `clickhouse_backup_…\\system.parts_….jsonl`: tar names are
# slash-separated by definition, but the collector built them with
# filepath.Join, which uses the host separator. Extracted anywhere else that is
# ONE file whose name contains a backslash instead of a directory, so every
# glob below misses and the bundle reads as empty. Such bundles are already
# sitting in open cases, so the separator is normalised on the way in rather
# than asking those customers to collect again.
WINDOWS_SEPARATOR_NOTE = (
    "bundle was packed by a Windows build that wrote backslash path separators into the "
    "archive (fixed in the collector); the entry names were normalised on extraction"
)


def _normalise_separators(tar: "tarfile.TarFile") -> bool:
    """Rewrite legacy Windows entry names to slashes. True when any was.

    Only names without a single "/" are Windows-shaped: those builds joined
    every component with a backslash. In a slash-separated name a backslash is
    an ordinary filename character — configuration/ and logs/ copy the
    server's files under their real names, so `a\\b.xml` next to `a/b.xml`
    is two files, and rewriting it would merge them on extraction.
    """
    touched = False
    for m in tar.getmembers():
        if "\\" in m.name and "/" not in m.name:
            m.name = m.name.replace("\\", "/")
            touched = True
    return touched


def _extracted_windows_bundle(path: str) -> bool:
    """A folder that plain tar extracted from a legacy Windows archive: flat
    files named `clickhouse_backup_…\\system.version_….jsonl`. Only where "/"
    is the separator — on Windows a backslash IS a directory."""
    if os.sep != "/":
        return False
    return any("\\system.version_" in f for f in os.listdir(path))


def safe_extract(archive: str, dest: str) -> bool:
    """Extract the bundle. Returns True when Windows separators were repaired."""
    with tarfile.open(archive, "r:*") as tar:
        repaired = _normalise_separators(tar)
        for m in tar.getmembers():
            name = m.name
            if name.startswith("/") or ".." in name.split("/") or m.issym() or m.islnk():
                die(f"refusing unsafe archive member: {name}")
            if not (m.isfile() or m.isdir()):  # devices, FIFOs, anything non-regular
                die(f"refusing non-regular archive member: {name} (type {m.type!r})")
        try:
            tar.extractall(dest, filter="data")  # Python ≥ 3.12
        except TypeError:
            tar.extractall(dest)
    return repaired


# Run folders and archives are named clickhouse_diagnostic_<ts>; bundles
# collected before the rename are clickhouse_backup_<ts> and sit in open cases,
# so both are read.
RUN_NAME_RE = re.compile(r"clickhouse_(?:diagnostic|backup)_(\d{8}_\d{6})")


def find_run_dir(path: str) -> str:
    if glob.glob(os.path.join(path, "system.version_*.*")):
        return path
    kids = [os.path.join(path, k) for k in os.listdir(path)
            if RUN_NAME_RE.fullmatch(k) and os.path.isdir(os.path.join(path, k))]
    # Newest by the timestamp in the name: sorted by name, every
    # clickhouse_diagnostic_* would sort after every clickhouse_backup_*.
    kids.sort(key=lambda k: RUN_NAME_RE.fullmatch(os.path.basename(k)).group(1))
    if len(kids) == 1:
        return kids[0]
    if kids:
        return kids[-1]
    die(f"{path} does not look like a clickhouse-diagnostic bundle (no system.version_* file)")
    return path


def require_jsonl(base: str) -> None:
    """Refuse a bundle collected with -output-format native or tsv.

    Every reader below globs ``*.jsonl``. On another format they all come back
    empty and the report renders as "version: unknown, active parts: 0,
    Findings (0)" — a false all-clear that looks exactly like a healthy server.
    Failing loudly is the only safe answer until the other formats are parsed.
    """
    if glob.glob(os.path.join(base, "system.version_*.jsonl")):
        return
    exts = {os.path.splitext(p)[1] for p in glob.glob(os.path.join(base, "system.*.*"))}
    exts.discard(".jsonl")
    if not exts:
        return
    found = " / ".join(sorted(e.lstrip(".") for e in exts))
    die(f"bundle was collected with -output-format {found}; this script reads .jsonl only, and on "
        f"{found} every check would silently report zero. Re-collect with -output-format jsonl "
        f"(the collector default) and re-run.")


_RUN_TS_SUFFIX = re.compile(r"\d{8}_\d{6}(\.\w+)?$")


def first(pattern: str, base: str):
    """The first file of one collector. A pattern ending in `_*.<ext>` means
    "<collector>_<run timestamp>.<ext>": the * must be the timestamp, so
    system.replicas_*.jsonl never returns system.replicas_problem_tables_* —
    which it did whenever the replicas collector itself had failed."""
    hits = sorted(glob.glob(os.path.join(base, pattern)))
    name = os.path.basename(pattern)
    star = name.find("_*")
    if star >= 0 and name.count("*") == 1:
        prefix = name[:star + 1]
        hits = [h for h in hits if _RUN_TS_SUFFIX.fullmatch(os.path.basename(h)[len(prefix):] or "")]
    return hits[0] if hits else None


def read_jsonl(path):
    rows = []
    if not path or not os.path.exists(path):
        return rows
    with open(path, encoding="utf-8", errors="replace") as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError:
                continue
    return rows


def line_count(path: str) -> int:
    n = 0
    with open(path, "rb") as fh:
        for _ in fh:
            n += 1
    return n


# ----------------------------------------------------------------------------- analysis

def inventory(base: str):
    files = []
    for root, _dirs, names in os.walk(base):
        # The reading guide the tool writes into every bundle (this skill and
        # AGENTS.md) is not evidence: keep it out of the inventory.
        if root == base:
            _dirs[:] = [d for d in _dirs if d != "skills"]
            names = [n for n in names if n != "AGENTS.md"]
        for n in sorted(names):
            p = os.path.join(root, n)
            rel = os.path.relpath(p, base)
            size = os.path.getsize(p)
            entry = {"file": rel, "bytes": size}
            if n.endswith((".jsonl", ".tsv")):
                entry["rows"] = max(0, line_count(p) - (2 if n.endswith(".tsv") else 0))
            if rel.startswith("logs" + os.sep) and size > 0:
                with open(p, "rb") as fh:
                    head = fh.readline(200).decode("utf-8", "replace")
                if head.startswith(TRUNC_HEADER):
                    entry["truncated"] = head.strip()
            files.append(entry)
    return files


def detect_mode(base: str, files) -> str:
    """gov: no dashboard/crash_log/stack_trace, alerts_summary.json present, hashed names.
    cloud: clusters point at *.clickhouse.cloud or part_log carries several hostnames."""
    # The collector wrote the mode it actually ran in (v0.5+ header); an
    # onprem run that switched to cloud collection on a SharedMergeTree
    # cluster says `mode: cloud` there while its part_log may still show one
    # host. The heuristics below are for bundles without the header.
    xl = os.path.join(base, "execution_log.txt")
    if os.path.exists(xl):
        with open(xl, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                if line.startswith("Summary"):
                    break
                m = re.match(r"^mode:\s+(cloud|onprem|gov)\b", line)
                if m:
                    return m.group(1)
    names = {f["file"] for f in files}
    has = lambda prefix: any(n.startswith(prefix) for n in names)
    if not has("dashboard.html") and not has("system.crash_log_") and not has("system.stack_trace_") and "alerts_summary.json" in names:
        return "gov"
    clusters = read_jsonl(first("system.clusters_*.jsonl", base))
    if any("clickhouse.cloud" in str(r.get("host_name", "")) for r in clusters):
        return "cloud"
    pl = read_jsonl(first("system.part_log_*_days_*.jsonl", base))
    hosts = {r.get("hostname") for r in pl if r.get("hostname")}
    if len(hosts) > 1:
        return "cloud"
    return "onprem"


def load_dashboard_data(base: str):
    p = os.path.join(base, "dashboard.html")
    if not os.path.exists(p):
        return None
    with open(p, encoding="utf-8", errors="replace") as fh:
        html = fh.read()
    m = re.search(r"const DATA = (\{.*?\});\s*\n", html, re.S)
    if not m:
        return None
    try:
        return json.loads(m.group(1))
    except json.JSONDecodeError:
        return None


# Keeper's own four-letter replies, keeper/<host>_<port>.txt (v0.7+; isro,
# lgif, conf and dirs since the collector learned them). One dict per member:
# its state, and the numbers the HC-3.18-3.20 checks read.
KEEPER_NOT_SERVING = "This instance is not currently serving requests"
# Apache ZooKeeper words it "This ZooKeeper instance is not currently serving requests".
KEEPER_NOT_SERVING_RE = re.compile(r"^This (ZooKeeper )?instance is not currently serving requests$")


def keeper_not_serving(body: str) -> bool:
    return bool(KEEPER_NOT_SERVING_RE.match((body or "").strip()))
INT32_MAX = 2**31 - 1


def read_keeper_members(base: str) -> list:
    members = []
    for path in sorted(glob.glob(os.path.join(base, "keeper", "*.txt"))):
        try:
            text = open(path, encoding="utf-8", errors="replace").read()
        except OSError:
            continue
        m = re.search(r"^# target: (\S+)", text, re.M)
        em = re.search(r"^# ensemble: (\S+)", text, re.M)  # absent before the ensemble was recorded
        sec = {}
        for part in re.split(r"\n## ", "\n" + text)[1:]:
            name, _, body = part.partition("\n")
            sec[name.strip()] = body.strip()

        def answered(cmd):
            # A reply cut short by the read deadline is kept in the file and
            # followed by an "error: timeout … reply truncated" line: its
            # counters are incomplete — a cut-off last_log_idx parses as a
            # smaller number — so a section with any collector error line is
            # not evidence.
            b = sec.get(cmd, "")
            if not b or keeper_not_serving(b) or b.startswith(("skipped", "(empty reply")):
                return False
            return not any(line.startswith("error:") for line in b.splitlines())

        kv = {}
        for cmd, sep in (("lgif", "\t"), ("mntr", "\t"), ("conf", "="), ("dirs", ":")):
            if answered(cmd):
                for line in sec[cmd].splitlines():
                    k, found, v = line.partition(sep)
                    if found:
                        kv[(cmd, k.strip())] = v.strip()
        # "not serving" is Keeper's own answer; "probe failed" is the
        # collector's — a timeout or a refused connection before srvr/mntr
        # answered — and says nothing about the voters' links to each other.
        if any(keeper_not_serving(b) for b in sec.values()):
            state = "not serving"
        elif answered("srvr") or answered("mntr"):
            state = "serving"
        elif any(line.startswith("error:") for b in sec.values() for line in b.splitlines()):
            state = "probe failed"
        else:
            state = "unknown"
        role = kv.get(("mntr", "zk_server_state"))
        if not role and answered("srvr"):
            rm = re.search(r"^Mode: (\S+)", sec["srvr"], re.M)
            role = rm.group(1) if rm else None
        vm = re.search(r"v?(\d+)\.(\d+)", (kv.get(("mntr", "zk_version")) or "")
                       or (re.search(r"^ClickHouse Keeper version: (\S+)", sec.get("srvr", ""), re.M) or [None, ""])[1])
        members.append({"member": m.group(1) if m else os.path.basename(path), "state": state, "role": role,
                        "ensemble": em.group(1) if em else None,
                        "version": (int(vm.group(1)), int(vm.group(2))) if vm else None,
                        "kv": {k: num(v) if num(v) is not None else v for k, v in kv.items()}})
    return members


# ---- system.aggregated_zookeeper_log (26.3+): who loads Keeper, when it got
# slow, where znodes pile up (HC-3.21-3.23, P-62-P-68). The three files exist
# only on servers >= 26.3; absent files say nothing about Keeper.
AZL_MIN = "system.aggregated_zookeeper_log_by_minute_1_day"
AZL_HOUR = "system.aggregated_zookeeper_log_by_hour_2_days"
AZL_PATHS = "system.aggregated_zookeeper_log_paths_1_day"
AZL_REMOVES = ("Remove", "TryRemove", "RemoveRecursive")
AZL_DEDUP = ("/blocks", "/async_blocks", "/deduplication_hashes")


def count_h(n) -> str:
    n = num(n) or 0
    for div, unit in ((1e9, "B"), (1e6, "M"), (1e3, "k")):
        if abs(n) >= div:
            return f"{n / div:.1f}{unit}"
    return str(int(n))


def _median(xs):
    xs = sorted(xs)
    if not xs:
        return 0
    m = len(xs) // 2
    return xs[m] if len(xs) % 2 else (xs[m - 1] + xs[m]) / 2


def znode_counts(base: str) -> list:
    """zk_znode_count per Keeper member from keeper/<member>.txt mntr replies."""
    out = []
    for path in sorted(glob.glob(os.path.join(base, "keeper", "*.txt"))):
        try:
            text = open(path, encoding="utf-8", errors="replace").read()
        except OSError:
            continue
        m = re.search(r"^zk_znode_count\s+(\d+)", text, re.M)
        if m:
            out.append({"member": os.path.basename(path)[:-4], "znodes": int(m.group(1))})
    return out


def distribution_queue_checks(base: str, add) -> None:
    """HC-3.26: the send queues of async Distributed inserts.

    system.distribution_queue (23.3+, onprem/gov) is a snapshot: one row per
    Distributed table and remote shard. A queue is failing when last_exception
    is set (cleared by the next successful send; gov: has_exception) — every
    later file waits behind the failing one. error_count is never reset (only
    halved every 5 min while files are sent), so it is context; data_files
    alone is the flush buffer. metric_log_7_days (24.1+ rung) adds the hours.
    """
    dq = read_jsonl(first("system.distribution_queue_*.jsonl", base))
    src = "system.distribution_queue"
    if dq:
        big = 1 << 62

        def name(r):
            return f"{r.get('database')}.{r.get('table')}"

        def failing(r):
            return bool(r.get("last_exception")) or num(r.get("has_exception")) == 1

        def real(v):
            """A queue counter, or None when it underflowed (near 2^64)."""
            n = num(v) or 0
            return None if n >= big else n

        def shown(v, fmt=str):
            n = real(v)
            return "counter underflow" if n is None else fmt(n)

        fail = [r for r in dq if failing(r)]
        fail.sort(key=lambda r: -(real(r.get("data_compressed_bytes")) or 0))
        if fail:
            codes = Counter(num(r.get("last_exception_code")) or 0 for r in fail)
            worst = fail[0]
            add("warning", "distributed",
                f"{len(fail)} Distributed insert queue(s) failing — every file waits behind the one that fails",
                f"worst {name(worst)}: {shown(worst.get('data_files'))} file(s) waiting ({shown(worst.get('data_compressed_bytes'), human)}), {worst.get('error_count')} failed sends, "
                f"last at {worst.get('last_exception_time') or '?'}; codes: "
                + ", ".join(f"{ERROR_NAMES.get(c, c)}×{n}" for c, n in codes.most_common(4))
                + f" — {src} last_exception; the fix depends on the code (P-69)", "HC-3.26")
        broken = [r for r in dq if (num(r.get("broken_data_files")) or 0) > 0]
        if broken:
            add("warning", "distributed", f"{len(broken)} queue(s) with broken files — their rows never reached the shard",
                ", ".join(f"{name(r)} {r.get('broken_data_files')} file(s)" for r in broken[:4])
                + f" — {src} broken_data_files; files in <data_path>/broken/ stay until removed (P-69)", "HC-3.26")
        stopped = [r for r in dq if not failing(r) and num(r.get("is_blocked")) == 1 and (num(r.get("data_files")) or 0) > 0]
        if stopped:
            add("warning", "distributed", f"{len(stopped)} queue(s) stopped by hand with files waiting (SYSTEM STOP DISTRIBUTED SENDS)",
                ", ".join(f"{name(r)} {r.get('data_files')} file(s)" for r in stopped[:4]) + f" — {src} is_blocked", "HC-3.26")
        under = [r for r in dq if (num(r.get("data_files")) or 0) >= big or (num(r.get("data_compressed_bytes")) or 0) >= big]
        if under:
            add("info", "distributed", f"{len(under)} queue(s) with a counter near 2^64 — a counter decremented below zero (a server bug seen after upgrades), not a backlog",
                ", ".join(name(r) for r in under[:4]) + f" — {src} data_files / data_compressed_bytes", "HC-3.26")
        recovered = [r for r in dq if not failing(r) and (num(r.get("error_count")) or 0) > 0
                     and (num(r.get("data_files")) or 0) == 0 and not (num(r.get("broken_data_files")) or 0)]
        if recovered:
            add("info", "distributed", f"{len(recovered)} queue(s) recovered — failed sends counted, none failing now (error_count is never reset, so it is not a symptom)",
                ", ".join(f"{name(r)}: {r.get('error_count')}, last {r.get('last_exception_time') or '?'}" for r in recovered[:4]), "HC-3.26")
        # Disk pressure, per disk: each queue's bytes go to the disk whose
        # path is the longest prefix of its data_path, and are compared with
        # that disk's free space only. Without the mapping (gov hashes both
        # paths) the comparison is information — another disk's free space
        # says nothing about where these files are.
        disks = read_jsonl(first("system.disks_*.jsonl", base))
        mounts = sorted(((str(d.get("path") or ""), d) for d in disks if str(d.get("path") or "").startswith("/")),
                        key=lambda m: -len(m[0]))
        per_disk, unmapped = {}, 0
        for r in dq:
            b = num(r.get("data_compressed_bytes")) or 0
            if not b or b >= big:
                continue
            dp = str(r.get("data_path") or "")
            disk = next((d for path, d in mounts if dp.startswith(path)), None)
            if disk is None:
                unmapped += b
            else:
                key = disk.get("name")
                per_disk[key] = (per_disk.get(key, (0, disk))[0] + b, disk)
        for dname, (b, disk) in sorted(per_disk.items(), key=lambda kv: -kv[1][0]):
            free = num(disk.get("free_bytes"))
            if free is not None and b >= 0.1 * free:
                add("warning", "distributed", f"Distributed queues waiting to be sent on disk `{dname}`: {human(b)} — {human(free)} free",
                    f"{src} data_compressed_bytes of the queues under {disk.get('path')}, against system.disks free_bytes", "HC-3.26")
        local = [num(d.get("free_bytes")) for d in disks if str(d.get("type", "")).lower() == "local" and num(d.get("free_bytes")) is not None]
        if unmapped and local and unmapped >= 0.1 * min(local):
            add("info", "distributed", f"Distributed queues waiting to be sent: {human(unmapped)} — the disk that holds them is not known "
                f"(paths not comparable, e.g. hashed in gov); the fullest local disk has {human(min(local))} free",
                f"{src} data_compressed_bytes, system.disks free_bytes — check the table's disk before calling it disk pressure", "HC-3.26")
    ml = read_jsonl(first("system.metric_log_7_days_*.jsonl", base))
    if ml and "max_distributed_files" in ml[0]:
        rejected = sum(num(r.get("distributed_rejected_inserts")) or 0 for r in ml)
        delayed = sum(num(r.get("distributed_delayed_inserts")) or 0 for r in ml)
        if rejected:
            add("warning", "distributed", f"{rejected} insert(s) refused with 574 DISTRIBUTED_TOO_MANY_PENDING_BYTES",
                "system.metric_log_7_days distributed_rejected_inserts — a queue passed the table's bytes_to_throw_insert", "HC-3.26")
        if delayed:
            add("info", "distributed", f"{delayed} insert(s) delayed by bytes_to_delay_insert",
                "system.metric_log_7_days distributed_delayed_inserts", "HC-3.26")


# Memory that has a byte count of its own: caches, merges and queries. What
# MemoryTracking holds beyond these is "unexplained" — not necessarily a leak,
# but nothing the bundle can name directly. FilesystemCacheBytes is the on-DISK
# cache and is deliberately absent.
_MEM_PARTS_METRICS = ("MarkCacheBytes", "UncompressedCacheBytes", "IndexMarkCacheBytes", "IndexUncompressedCacheBytes",
                      "QueryCacheBytes", "QueryConditionCacheBytes", "CompiledExpressionCacheBytes", "PrimaryIndexCacheBytes",
                      "PageCacheBytes", "MergesMutationsMemoryTracking")
_MEM_PARTS_ASYNC = ("TotalPrimaryKeyBytesInMemoryAllocated", "TotalIndexGranularityBytesInMemoryAllocated", "QueriesMemoryUsage")
# Bytes per cached object of an object-storage-with-Keeper disk's metadata
# cache, fitted across 28 nodes of one cluster (memory ~ 16.4 GiB + 361 B per
# object). A heuristic: the check leans on the share it explains, not on the
# exact constant.
_KEEPER_META_BYTES_PER_OBJECT = 360


def memory_checks(base: str, add) -> None:
    """HC-5.1 (tracked memory against the server limit, and its trend),
    HC-5.10 (how much of it no cache, merge or query accounts for) and P-70
    (a metadata cache of an object-storage-with-Keeper disk that explains it).

    system.metrics carries one row per metric, plus `hostname` in a cloud
    collection (or an onprem run switched to one) — then every replica is
    judged and ranked."""
    met = read_jsonl(first("system.metrics_*.jsonl", base))
    if not met:
        return
    asy = read_jsonl(first("system.asynchronous_metrics_*.jsonl", base))
    ss = {r.get("name"): r.get("value") for r in read_jsonl(first("system.server_settings_*.jsonl", base))}

    def by_host(rows):
        out = {}
        for r in rows:
            v = num(r.get("value"))
            if v is None:
                continue
            out.setdefault(r.get("hostname") or "", {})[r.get("metric")] = v
        return out

    hm, ha = by_host(met), by_host(asy)
    gib = 1 << 30

    def limit_for(host):
        lim = num(ss.get("max_server_memory_usage")) or 0
        if lim > 0:
            return lim
        # Auto (0): the server takes the ratio of the memory it may use —
        # the cgroup ceiling in a container (CGroupMemoryTotal, 0 = none),
        # not the host's RAM, which can be many times larger.
        a = ha.get(host, ha.get("", {}))
        ram = a.get("OSMemoryTotal") or 0
        cg = a.get("CGroupMemoryTotal") or 0
        if cg > 0 and (not ram or cg < ram):
            ram = cg
        ratio = num(ss.get("max_server_memory_usage_to_ram_ratio")) or 0.9
        return ram * ratio if ram else 0

    nodes = []
    for host, m in hm.items():
        tracked = m.get("MemoryTracking")
        if not tracked:
            continue
        a = ha.get(host, {})
        # The byte-counted caches moved between tables over versions (25.x
        # reports MarkCacheBytes & co. in asynchronous_metrics): take each from
        # metrics, else from the same host's asynchronous_metrics.
        explained = (sum(m[k] if k in m else a.get(k, 0) for k in _MEM_PARTS_METRICS)
                     + sum(a.get(k, 0) for k in _MEM_PARTS_ASYNC))
        nodes.append({"host": host, "tracked": tracked, "limit": limit_for(host), "explained": explained,
                      "objects": m.get("MetadataFromKeeperCacheObjects", 0), "async": a})
    if not nodes:
        return
    nodes.sort(key=lambda n: -n["tracked"])
    src = "system.metrics MemoryTracking, system.server_settings max_server_memory_usage"

    # HC-5.1 — memory against the limit; on one node, also its slope.
    hot = [n for n in nodes if n["limit"] and n["tracked"] >= 0.8 * n["limit"]]
    if hot:
        worst = max(hot, key=lambda n: n["tracked"] / n["limit"])  # nearest ITS limit, not the largest
        pct = 100 * worst["tracked"] / worst["limit"]
        who = f" on {worst['host']}" if worst["host"] else ""
        ev = f"tracked memory {human(worst['tracked'])} = {pct:.0f} % of the server limit ({human(worst['limit'])}){who}"
        if len(nodes) > 1:
            ev += f"; {len(hot)} of {len(nodes)} hosts ≥ 80 %"
        # Hours without samples are not rows, so the fit runs on the hours'
        # own timestamps and the span is the elapsed time, not the row count.
        ml = [r for r in read_jsonl(first("system.metric_log_7_days_*.jsonl", base))
              if num(r.get("avg_memory_tracking_bytes")) and parse_dt(r.get("time"))]
        if len(nodes) == 1 and len(ml) >= 6:
            ys = [num(r["avg_memory_tracking_bytes"]) for r in ml]
            t0 = parse_dt(ml[0]["time"])
            xs = [(parse_dt(r["time"]) - t0).total_seconds() / 3600 for r in ml]
            mx, my = sum(xs) / len(xs), sum(ys) / len(ys)
            den = sum((x - mx) ** 2 for x in xs)
            slope = sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / den if den else 0  # bytes per hour
            if slope > 0:
                ev += f"; rising {slope * 24 / gib:.1f} GiB a day over {max(xs) - min(xs):.0f} h of metric_log"
                left = (worst["limit"] - worst["tracked"]) / slope
                ev += f" — about {int(left)} h to the limit" if left >= 0 else " — already past the limit"
        add("critical" if pct >= 90 else "warning", "memory", "server memory close to its limit",
            ev + f" — {src}", "HC-5.1")

    # HC-5.10 — what holds it.
    def unexplained(n):
        return n["tracked"] - n["explained"]

    heavy = [n for n in nodes if (not n["limit"] or n["tracked"] >= 0.5 * n["limit"])
             and unexplained(n) >= 0.5 * n["tracked"] and unexplained(n) >= 8 * gib]
    if not heavy:
        return
    w = heavy[0]
    a = w["async"]
    alloc, resid = a.get("jemalloc.allocated"), a.get("jemalloc.resident")
    frag = ""
    if alloc and resid:
        frag = ("; jemalloc allocated " + human(alloc) + ", resident " + human(resid) +
                (" — allocations, not fragmentation" if resid - alloc < 0.1 * w["tracked"] else " — part of it is fragmentation"))
    who = f" on {w['host']}" if w["host"] else ""
    add("warning", "memory",
        f"{human(unexplained(w))} ({100 * unexplained(w) / w['tracked']:.0f} %) of tracked memory{who} not held by queries, merges or caches",
        f"MemoryTracking {human(w['tracked'])}, caches + merges + queries {human(w['explained'])}{frag} — "
        "system.metrics / system.asynchronous_metrics (FilesystemCacheBytes is on disk and not counted)", "HC-5.10")

    # P-70 — a metadata cache of an object-storage-with-Keeper disk that explains it.
    # Most of the TRACKED memory, not half of the unexplained share (which
    # could be a quarter of the total).
    cached = [n for n in heavy if n["objects"] >= 10_000_000
              and n["objects"] * _KEEPER_META_BYTES_PER_OBJECT >= 0.5 * n["tracked"]]
    if not cached:
        return
    c = max(cached, key=lambda n: n["tracked"] / n["limit"] if n["limit"] else 0)
    est = c["objects"] * _KEEPER_META_BYTES_PER_OBJECT
    ev = (f"MetadataFromKeeperCacheObjects = {int(c['objects']):,} — at ~{_KEEPER_META_BYTES_PER_OBJECT} B each about "
          f"{human(est)} of the {human(unexplained(c))} unexplained")
    if len(nodes) > 1:
        ev += "; hosts: " + ", ".join(f"{n['host']} {n['tracked'] / gib:.1f} GiB / {n['objects'] / 1e6:.1f}M objects" for n in cached[:5])
        top = max(n["objects"] for n in nodes)
        small = [n["host"] for n in nodes if n["objects"] < 0.1 * top]
        if small:
            ev += "; stay small: " + ", ".join(small[:8]) + " — compare their role (merges, inserts, reads)"
        if len(nodes) >= 4:
            xs = [n["objects"] for n in nodes]
            ys = [n["tracked"] for n in nodes]
            mx, my = sum(xs) / len(xs), sum(ys) / len(ys)
            sxx = sum((x - mx) ** 2 for x in xs)
            syy = sum((y - my) ** 2 for y in ys)
            if sxx and syy:
                b = sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / sxx
                r2 = (b * b * sxx) / syy
                if r2 >= 0.9 and b > 0:
                    ev += f"; across {len(nodes)} hosts memory ≈ {human(my - b * mx)} + {b:.0f} B × objects (r² {r2:.2f})"
    ev += (" — an estimate, not a measurement (the cache reports objects, not bytes): confirm first on a node whose cache "
           "is small — SYSTEM DROP DISK METADATA CACHE <disk>; SYSTEM JEMALLOC PURGE, one node at a time, stalls it about 94 s "
           "per 25M objects — both MemoryTracking and the object count must fall; only then treat the cache as the holder")
    add("critical" if c["limit"] and c["tracked"] >= 0.9 * c["limit"] else "warning", "memory",
        "memory consistent with P-70: the metadata cache of an object-storage-with-Keeper disk could hold most of it", ev, "HC-5.10/P-70")


_CATALOG_STUCK_RE = re.compile(r"State update to version \d+ is not finished on (\d+) of (\d+) hosts")


def cloud_patterns_checks(base: str, add) -> None:
    """P-71 (a replica stuck applying the replicated catalog state), P-72 (an
    access check tightened in a minor build breaks a working object), P-73
    (deduplicated async inserts on SharedMergeTree — check for a TRUNCATE /
    DROP PARTITION before them) and P-74 (a filesystem cache larger than all
    MergeTree data: entries for parts that no longer exist)."""
    version = (read_jsonl(first("system.version_*.jsonl", base)) or [{}])[0].get("version") or "?"
    errs = read_jsonl(first("system.errors_*.jsonl", base))

    # P-71 — every DDL waits for the replica that cannot apply the state.
    # The collector keeps one sample message per hour, type and code, so the
    # count comes from catalog_state_timeouts (exact); bundles without that
    # column only show that at least one sampled message matched.
    ex = read_jsonl(first("system.query_log_exceptions_1_day_*.jsonl", base))
    exact = sum(num(r.get("catalog_state_timeouts")) or 0 for r in ex)
    sampled = [m for m in (_CATALOG_STUCK_RE.search(str(r.get("exception") or "")) for r in ex) if m]
    has_col = any("catalog_state_timeouts" in r for r in ex)
    if exact or (sampled and not has_col):
        shape = f" on {sampled[-1].group(1)} of {sampled[-1].group(2)} hosts" if sampled else ""
        if exact:
            ev = f"{int(exact)} DDL failed in the last day with 159 \"State update to version N is not finished{shape}\""
        else:
            ev = (f"DDL failed with 159 \"State update to version N is not finished{shape}\" "
                  "(sampled message; this bundle has no exact count)")
        # The stuck replica retries the same step every few seconds, so its
        # counter for one code is far above the others and was last raised
        # just before collection. A cumulative counter cannot show growth —
        # only that it was raised recently and how often since start.
        collected = parse_dt((read_jsonl(first("system.version_*.jsonl", base)) or [{}])[0].get("collected_at"))
        if collected:
            recent = [r for r in errs if (num(r.get("value")) or 0) >= 100 and parse_dt(r.get("last_error_time"))
                      and 0 <= (collected - parse_dt(r.get("last_error_time"))).total_seconds() <= 600]
            recent.sort(key=lambda r: -(num(r.get("value")) or 0))
            if recent:
                ev += ("; raised within 10 min of collection: " +
                       ", ".join(f"{r.get('hostname') or 'this node'} {r.get('name')} ×{int(num(r.get('value')) or 0)} since start"
                                 for r in recent[:3]))
        add("warning", "ddl", "one replica cannot apply the replicated catalog state — every DDL waits for it", ev +
            " — system.query_log_exceptions_1_day, system.errors; restart that replica for a stuck MV/column step, escalate when the step is rejected (P-71)", "HC-3.27/P-71")

    # P-72 — an access check that now also runs on internal / remote legs.
    hits = []
    for r in read_jsonl(first("system.dictionaries_*.jsonl", base)):
        if "Refusing to forward a query over the cluster secret" in str(r.get("last_exception") or ""):
            hits.append(f"dictionary {r.get('database')}.{r.get('name')}: cluster secret refused (516)")
    for r in read_jsonl(first("system.view_refreshes_*.jsonl", base)):
        e = str(r.get("exception") or "")
        if "IP_ADDRESS_NOT_ALLOWED" in e or "Code: 195" in e:
            hits.append(f"refreshable view {r.get('database')}.{r.get('view')}: IP_ADDRESS_NOT_ALLOWED on a remote read (definer host restriction)")
    # system.errors keeps its last message until a restart: only a denial
    # raised in the day before collection is part of a current regression;
    # an older one is reported as history, with its time.
    collected = parse_dt((read_jsonl(first("system.version_*.jsonl", base)) or [{}])[0].get("collected_at"))
    history = []
    for r in errs:
        if num(r.get("code")) == 497 and "dictGet" in str(r.get("last_error_message") or ""):
            last = parse_dt(r.get("last_error_time"))
            line = f"ACCESS_DENIED ×{int(num(r.get('value')) or 0)} since start asking for dictGet, last at {r.get('last_error_time')}"
            if collected and last and (collected - last).total_seconds() > 86400:
                history.append(line)
            else:
                hits.append(line + " (tables with dictGet ALIAS columns)")
    if history and not hits:
        add("info", "access", "an older dictGet access denial is still in system.errors (cumulative since start)",
            "; ".join(history[:3]) + " — not raised in the last day; if reads of a dictGet ALIAS table failed then, see P-72", "HC-1.6/P-72")
    if hits:
        add("warning", "access", "objects that worked now fail an access check — consistent with a check tightened in a minor build",
            "; ".join(hits[:5]) + f" — server version {version}; compare the first failure time with the last upgrade (P-72)", "HC-1.6/P-72")

    # P-73 — deduplicated async inserts on SharedMergeTree.
    # SharedMergeTree as analyse() decides it: the server's cloud_mode, else
    # Shared* tables — the collection mode says nothing about the engine.
    settings = read_jsonl(first("system.settings_*.jsonl", base))
    smt = (any(r.get("name") == "cloud_mode" and str(r.get("value")) in ("1", "true") for r in settings)
           or any(str(r.get("engine", "")).startswith("Shared") for r in read_jsonl(first("system.tables_*.jsonl", base))))
    ev = read_jsonl(first("system.events_*.jsonl", base))
    dup = sum(num(r.get("value")) or 0 for r in ev if r.get("event") == "DuplicatedAsyncInserts")
    total = sum(num(r.get("value")) or 0 for r in ev if r.get("event") == "AsyncInsertQuery")
    if dup and smt:
        add("info", "inserts", f"{int(dup)} async insert(s) deduplicated since start" + (f" (of {int(total)})" if total else ""),
            "system.events DuplicatedAsyncInserts — normal for client retries; if a TRUNCATE / DROP PARTITION ran shortly before and "
            "rows are missing, a replica's dedup cache may be stale (P-73)", "HC-7.10/P-73")

    # P-74 — a cache cannot legitimately hold more than the data that exists.
    met = read_jsonl(first("system.metrics_*.jsonl", base))
    asy = read_jsonl(first("system.asynchronous_metrics_*.jsonl", base))
    def per_host(rows, name):
        out = {}
        for r in rows:
            if r.get("metric") == name and num(r.get("value")) is not None:
                out[r.get("hostname") or ""] = num(r.get("value"))
        return out
    cache, elems, data = per_host(met, "FilesystemCacheSize"), per_host(met, "FilesystemCacheElements"), per_host(asy, "TotalBytesOfMergeTreeTables")
    for host, c in sorted(cache.items(), key=lambda kv: -kv[1]):
        d = data.get(host)
        if d is not None and c >= 10 * (1 << 30) and c > d:  # 0 is measured: no data left at all
            who = f" on {host}" if host else ""
            e = elems.get(host)
            # Information, not a warning: the cache also holds external S3
            # data (s3() reads, S3 / Iceberg tables) that
            # TotalBytesOfMergeTreeTables does not count.
            add("info", "cache", f"filesystem cache holds {human(c)}{who} — more than all {human(d)} of MergeTree data on the server",
                (f"{int(e):,} elements; " if e else "") + "system.metrics FilesystemCacheSize vs system.asynchronous_metrics "
                "TotalBytesOfMergeTreeTables — consistent with entries for parts another replica removed (P-74) unless external "
                "S3 data is read through this cache; check that before capping max_elements", "HC-4.11/P-74")
            break


_BK_START = ("CREATING_BACKUP", "RESTORING")


def _dt_us(v):
    """A DateTime64(6) string with its microseconds (parse_dt keeps whole
    seconds only, and lab backups take milliseconds)."""
    try:
        return datetime.fromisoformat(str(v))
    except (TypeError, ValueError):
        return parse_dt(v)


def _backup_cause(code, text, duration_s):
    """The cause an error code points at, in a few words (P-76)."""
    t = (text or "").lower()
    if code == 159:
        if duration_s and abs(duration_s - 3600) <= 60:
            return "a max_execution_time was applied to the backup — run it with max_execution_time = 0"
        return "timeout"
    if code == 499:
        if "reduce your request rate" in t or "slowdown" in t or "slow down" in t:
            return "throttling — lower backup_threads / restore_threads"
        if "access denied" in t or "accessdenied" in t or "403" in t:
            return "Access Denied — credentials, or a native copy between different credentials (allow_s3_native_copy = 0)"
        if "does not exist" in t or "nosuchkey" in t:
            return "a source object vanished mid-operation (a part removed during the backup)"
        return "S3 error" + ("" if t else " (text not collected)")
    return {241: "memory limit", 999: "Keeper session lost during the operation", 598: "the destination already holds a backup (or a .lock was left)",
            608: "the restore target is not empty or differs", 253: "a restored replicated table keeps the original Keeper path",
            605: "backup entry not found", 663: "benign (inconsistent metadata, retried)", 318: "backups.allowed_path / allowed_disk not configured"}.get(code, "")


def _backup_log_absent_by_design(base: str) -> bool:
    """execution_log.txt says backup_log has no history to read: skipped as
    "no backup recorded", or failed with code 36 because merge() found no
    backup_log table (bundles before v0.12)."""
    xl = os.path.join(base, "execution_log.txt")
    if not os.path.isfile(xl):
        return False
    with open(xl, encoding="utf-8", errors="replace") as fh:
        for line in fh:
            cells = [c.strip() for c in line.strip().strip("|").split("|")]
            if len(cells) < 10 or cells[1] != "collector" or not cells[2].startswith("system.backup_log"):
                continue
            if cells[4] == "skipped" and cells[8].startswith("no backup recorded"):
                return True
            if cells[4] == "failed" and "Code: 36" in cells[9] and "regular expression" in cells[9]:
                return True
    return False


def backup_checks(base: str, add) -> None:
    """HC-12 (P-76, P-77): backups and restores from backup_log (one row per
    operation) and system.backups (in memory, the running ones)."""
    ops = read_jsonl(first("system.backup_log_30_days_*.jsonl", base))
    now_rows = read_jsonl(first("system.backups_*.jsonl", base))
    has_now = bool(first("system.backups_*.jsonl", base))
    if not ops and not now_rows:
        return
    # backup_log is flushed every 7.5 s: an operation that ended just before
    # collection is only in system.backups — entirely, or with just its start
    # row in the log. Its end wins over a start row (failed or done, not
    # killed) and is added when the log lacks it. An operation is its host
    # and id (an ON CLUSTER backup has one id on every replica), hosts by
    # short name (backup_log: FQDN; cloud system.backups: hostName(); onprem
    # system.backups: none, one node — matched by id).
    def short(h):
        return str(h or "").split(".", 1)[0]

    ver = (read_jsonl(first("system.version_*.jsonl", base)) or [{}])[0]
    collected = parse_dt(ver.get("collected_at"))
    has_log = bool(first("system.backup_log_30_days_*.jsonl", base))
    # Without backup_log the in-memory list is not the history (after a
    # restart it holds only what ran since): failures, staleness and timings
    # are judged only when there is no history by design — the collector
    # skipped the log as "no backup recorded", or (before v0.12) the log
    # table did not exist yet (code 36 from merge()).
    history = has_log or _backup_log_absent_by_design(base)
    ops = [dict(r) for r in ops]
    by_key = {(short(r.get("hostname")), r.get("id")): i for i, r in enumerate(ops)}
    by_id = {}
    for i, r in enumerate(ops):
        by_id.setdefault(r.get("id"), i)
    for r in now_rows:
        st = r.get("status")
        if st in _BK_START:
            continue
        idx = by_key.get((short(r.get("hostname")), r.get("id"))) if r.get("hostname") else by_id.get(r.get("id"))
        x = dict(r, final_status=st, operation="restore" if str(st).startswith("RESTORE") else "backup")
        a, b = _dt_us(r.get("start_time")), _dt_us(r.get("end_time"))
        if a and b:
            x["duration_ms"] = (b - a).total_seconds() * 1000
        if idx is None:
            # Not in the log at all: unflushed only if it ended in the minutes
            # before collection; older, it is outside the window
            # (system.backups keeps everything since the server started).
            ended = parse_dt(r.get("end_time"))
            if has_log and not (collected and ended and 0 <= (collected - ended).total_seconds() <= 300):
                continue
            ops.append(x)
        elif ops[idx].get("final_status") in _BK_START:
            x.pop("hostname", None)
            ops[idx].update(x)
    src = "system.backup_log_30_days"

    def dur(r):
        d = num(r.get("duration_ms"))
        return d / 1000 if d is not None else None

    def human_s(s):
        if s < 1:
            return f"{s * 1000:.0f}ms"
        if s < 60:
            return f"{s:.1f}s" if s < 10 else f"{s:.0f}s"
        s = int(round(s))
        h, rem = divmod(s, 3600)
        m, sec = divmod(rem, 60)
        return (f"{h}h{m}m{sec}s" if h else f"{m}m{sec}s")

    # HC-12.1 — failures in the 24 h before collection, named by cause.
    if collected and history:
        failed = [r for r in ops if r.get("final_status") in ("BACKUP_FAILED", "RESTORE_FAILED") and parse_dt(r.get("end_time"))
                  and 0 <= (collected - parse_dt(r.get("end_time"))).total_seconds() <= 86400]
        if failed:
            parts = []
            for r in failed[:6]:
                code = int(num(r.get("error_code")) or 0)
                d = dur(r)
                cause = _backup_cause(code, r.get("error"), d)
                parts.append(f"{r.get('operation')} {r.get('name')}: {code} after {human_s(d) if d is not None else '?'}" + (f" — {cause}" if cause else ""))
            add("warning", "backups", f"{len(failed)} backup/restore failure(s) in the 24 h before collection",
                "; ".join(parts) + f" — {src} final_status, error_code (P-76)", "HC-12.1/P-76")

    # HC-12.2 — killed (the log stops at a start status, no longer running).
    running = [r for r in now_rows if r.get("status") in _BK_START]
    live = {(short(r.get("hostname")), r.get("id")) for r in running if r.get("hostname")}
    live_ids = {r.get("id") for r in running if not r.get("hostname")}

    def is_live(r):
        return (short(r.get("hostname")), r.get("id")) in live or r.get("id") in live_ids

    # Without system.backups nothing is called killed: age alone cannot tell
    # a killed operation from a long one still within its limit.
    killed = [r for r in ops if has_now and r.get("final_status") in _BK_START and not is_live(r)]
    if killed:
        add("warning", "backups", f"{len(killed)} backup/restore operation(s) killed — the log stops at their start and they are no longer running",
            "; ".join(f"{r.get('operation')} {r.get('name')} started {r.get('start_time')}" for r in killed[:5])
            + f" — {src}; a restart, crash or pod drain ends them (system.backups is lost on restart) (P-77)", "HC-12.2/P-77")

    # HC-12.2 — running past the size limit: 10 h for 1 TB or more, 4 h
    # below. A RESTORE knows its size; a running BACKUP only what it has
    # written, so it is judged by its host's largest success in the window
    # (an onprem row has no host: any) — with none and under 1 TB, slow.
    hist = {}
    for r in ops:
        if r.get("final_status") == "BACKUP_CREATED":
            for k in (short(r.get("hostname")), ""):
                hist[k] = max(hist.get(k, 0), num(r.get("total_size")) or 0)
    late = []
    for r in running:
        start = parse_dt(r.get("start_time"))
        if not (collected and start):
            continue
        size = num(r.get("total_size")) or 0
        known = r.get("status") == "RESTORING"
        if r.get("status") == "CREATING_BACKUP":
            h = hist.get(short(r.get("hostname")))
            if h is not None:
                size, known = max(size, h), True
            known = known or size >= 1e12
        limit = 10 * 3600 if size >= 1e12 else 4 * 3600
        elapsed = (collected - start).total_seconds()
        if elapsed > limit:
            late.append(f"{r.get('status')} {r.get('name')} {'stuck' if known else 'slow'} — running {human_s(elapsed)}, limit {limit // 3600} h for {human(size)}")
    if late:
        add("warning", "backups", f"{len(late)} backup/restore operation(s) running past their limit",
            "; ".join(late[:5]) + " — system.backups status, start_time, total_size; slow = a backup with no successful one on its host in the window and under 1 TB written (P-77)", "HC-12.2/P-77")

    # HC-12.3 — no successful backup in 48 h while backups ran.
    backups = [r for r in ops if r.get("operation") == "backup"]
    ok = [r for r in backups if r.get("final_status") == "BACKUP_CREATED" and parse_dt(r.get("end_time"))]
    last = max((parse_dt(r.get("end_time")) for r in ok), default=None)
    if history and backups and collected and (last is None or (collected - last).total_seconds() > 48 * 3600):
        since = f"since {last:%Y-%m-%d %H:%M:%S}" if last else "in the window"
        nfail = sum(1 for r in backups if r.get("final_status") == "BACKUP_FAILED" and (last is None or (parse_dt(r.get("end_time")) or last) > last))
        nrun = sum(1 for r in now_rows if r.get("status") == "CREATING_BACKUP")
        add("warning", "backups", f"no successful backup {since} — {nfail} failed after it" + (f"; {nrun} running now" if nrun else ""),
            f"{src} BACKUP_CREATED end_time" + (", system.backups status" if nrun else ""), "HC-12.3")

    # HC-12.4 — timings and sizes of the successful ones.
    durs = sorted(d for d in (dur(r) for r in ok) if d is not None and d >= 0)
    if durs and history:
        p50 = durs[(len(durs) - 1) // 2]
        rates = sorted((num(r.get("total_size")) or 0) / d for r, d in ((r, dur(r)) for r in ok) if d and d > 0)
        # total_size is the backup's logical size: server-side copies and
        # files taken from a base backup count in full, so size / duration
        # can be far above any network (a Cloud service backs up 1 TB in
        # seconds). Above 5 GiB/s it is not shown.
        med = rates[(len(rates) - 1) // 2] if rates else None
        if med is None:
            rate = ""
        elif med <= 5 * 1024 ** 3:
            rate = f", median {human(med)}/s"
        else:
            rate = ", throughput not shown (total_size counts server-side copies and base-backup files, not bytes moved)"
        restores = sum(1 for r in ops if r.get("operation") == "restore")
        nfailed = sum(1 for r in backups if r.get("final_status") == "BACKUP_FAILED")
        nrun = len({r.get("id") for r in now_rows if r.get("status") == "CREATING_BACKUP"})
        add("info", "backups", f"{len(ok)} successful backup(s), {nfailed} failed, {nrun} running, {restores} restore(s) in the window",
            f"duration p50 {human_s(p50)}, max {human_s(durs[-1])}{rate}; last success {last:%Y-%m-%d %H:%M:%S} — {src}", "HC-12.4")

    # Settings that decided slow backups: a stale low backup_threads.
    for r in read_jsonl(first("system.settings_*.jsonl", base)):
        if r.get("name") in ("backup_threads", "restore_threads") and str(r.get("changed")) in ("1", "true") and (num(r.get("value")) or 99) <= 8:
            add("info", "backups", f"{r.get('name')} = {r.get('value')} — a low value makes large backups / restores many times slower",
                "system.settings (changed); the default is 16 (P-77)", "HC-12.4/P-77")


def lag_and_schedule_pool_checks(base: str, add) -> None:
    """HC-3.24 (replication delay per host per hour) and HC-3.25 (schedule
    pool task types)."""
    rep = read_jsonl(first("system.asynchronous_metric_log_replication_3_days_*.jsonl", base))
    if rep:
        src = "system.asynchronous_metric_log_replication_3_days max_absolute_delay_s"
        worst = {}
        for r in rep:
            h, d = r.get("hostname") or "", num(r.get("max_absolute_delay_s")) or 0
            # every host counts, a host that never lagged included: it is
            # the evidence that a lag elsewhere was host-local
            if h not in worst or d > worst[h][0]:
                worst[h] = (d, r.get("time"))
        for h, (d, when) in sorted(worst.items(), key=lambda x: -x[1][0]):
            if d >= 300:
                hours = sum(1 for r in rep if (r.get("hostname") or "") == h and (num(r.get("max_absolute_delay_s")) or 0) >= 300)
                add("critical" if d >= 3600 else "warning", "replication",
                    f"replication delay reached {int(d)} s{' on ' + h if h else ''} at {when}; {hours} hour(s) at ≥ 5 min in the window",
                    src + " (hourly max; read max_inserts_in_queue / max_queue_size in the same hours)", "HC-3.24")
        if len(worst) >= 3:
            lagging = [h for h, (d, _) in worst.items() if d >= 300]
            if len(lagging) == 1:
                # Host-local only if every peer was OBSERVED in the lagging
                # hours and stayed under 60 s there: a peer with no rows in
                # those hours proves nothing.
                lh = lagging[0]
                hours = {r.get("time") for r in rep if (r.get("hostname") or "") == lh and (num(r.get("max_absolute_delay_s")) or 0) >= 300}
                peers = [h for h in worst if h != lh]
                covered = all(
                    any(r.get("time") in hours for r in rep if (r.get("hostname") or "") == p) and
                    all((num(r.get("max_absolute_delay_s")) or 0) < 60 for r in rep if (r.get("hostname") or "") == p and r.get("time") in hours)
                    for p in peers)
                if covered:
                    add("warning", "replication",
                        f"only {lh} lagged; every other host, observed in the same hours, stayed under 60 s — a host-local cause (its pools, its Keeper session)",
                        src, "HC-3.24/P-65")
    sp = read_jsonl(first("system.background_schedule_pool_log_by_type_1_day_*.jsonl", base))
    if sp:
        src = "system.background_schedule_pool_log_by_type_1_day"
        # Five pools write this log. Only BgSchPool is the pool that
        # background_schedule_pool_size sizes and HC-2.14 watches; Kafka
        # consumers (BgMBSchPool), Buffer flushes and Distributed sends run
        # for seconds in pools of their own and would otherwise top it.
        main = "BgSchPool"
        other_pools = {"BgMBSchPool": "Kafka/RabbitMQ/NATS", "BgBufSchPool": "Buffer flushes",
                       "BgDistSchPool": "Distributed sends", "IcebergSchPool": "Iceberg"}
        per_host, other = {}, {}
        for r in sp:
            pool = r.get("pool") or main
            t = r.get("task_type") or ""
            ms = num(r.get("total_ms")) or 0
            if pool == main:
                types = per_host.setdefault(r.get("hostname") or "", {})
            else:
                types = other.setdefault(pool, {})
            types[t] = types.get(t, 0) + ms
        # the leading task types of EACH host, busiest hosts first: one busy
        # replica must not hide what holds a quieter one's pool
        hosts = sorted(per_host.items(), key=lambda x: -sum(x[1].values()))
        shown = hosts[:12]
        if shown:
            parts = []
            for h, types in shown:
                top = sorted(types.items(), key=lambda x: -x[1])[:3]
                parts.append((f"{h}: " if h else "") + ", ".join(f"{t} {round(ms / 1000)} s" for t, ms in top))
            more = f" (+{len(hosts) - len(shown)} more host(s))" if len(hosts) > len(shown) else ""
            add("info", "replication", f"schedule pool ({main}), most time by task type — " + "; ".join(parts) + more,
                src + f" total_ms where pool = {main} (runs ≥ 30 ms only)", "HC-3.25")
        if other:
            parts = []
            for pool, types in sorted(other.items(), key=lambda x: -sum(x[1].values())):
                top = sorted(types.items(), key=lambda x: -x[1])[:2]
                label = f"{pool} ({other_pools[pool]})" if pool in other_pools else pool
                parts.append(f"{label}: " + ", ".join(f"{t} {round(ms / 1000)} s" for t, ms in top))
            add("info", "replication",
                "other schedule pools, not sized by background_schedule_pool_size (not HC-2.14) — " + "; ".join(parts),
                src + " total_ms by pool, all hosts", "HC-3.25")
        failing = {}
        for r in sp:
            if (num(r.get("errors")) or 0) > 0:
                k = (r.get("pool") or main, r.get("task_type") or "")
                f = failing.setdefault(k, [0, r.get("example_exception") or ""])
                f[0] += num(r.get("errors")) or 0
        for (pool, k), (n, ex) in sorted(failing.items(), key=lambda x: -x[1][0])[:3]:
            where = "" if pool == main else f" ({pool})"
            add("warning", "replication", f"schedule pool task {k}{where} failed {int(n)} time(s) in the last day" + (f": {ex[:160]}" if ex else ""),
                src + " errors / example_exception", "HC-3.25")


def config_merge_checks(base: str, add) -> None:
    """HC-10.11-10.14 from configuration/merge_report.txt (written by the
    tool from the sanitised source files and the merged preprocessed_configs/
    the server runs)."""
    path = os.path.join(base, "configuration", "merge_report.txt")
    if not os.path.isfile(path):
        return
    with open(path, encoding="utf-8", errors="replace") as fh:
        text = fh.read()
    src = "configuration/merge_report.txt"
    m = re.search(r"different values: (\d+)", text)
    n = int(m.group(1)) if m else 0
    if n:
        settings = re.findall(r"^(config|users): (\S+)$", text, re.M)
        wins = re.findall(r"running \(merged file\)\s+= (.*)$", text, re.M)
        shown = ", ".join(f"{p} = {w}" for (_, p), w in list(zip(settings, wins))[:4])
        add("warning", "config",
            f"{n} setting(s) are set differently in more than one configuration file; the server runs the merged value — {shown}{' …' if n > 4 else ''}",
            src + " (each file's value and the one that won)", "HC-10.11")
    stale = re.findall(r"^\s+(\S+)\s+changed (.+?) — NOT in the merged (?:config|users)\.xml", text, re.M)
    if stale:
        add("warning", "config",
            f"{len(stale)} configuration file(s) changed after the last successful load are not in the merged config — the reload failed or did not run: " +
            ", ".join(f"{f} ({when})" for f, when in stale[:4]),
            src + " — check logs/ for the config error", "HC-10.12")
    if "did not rewrite it when it started" in text:
        add("warning", "config",
            "the merged config the server runs is older than its last start: it was not rebuilt from the sources at startup",
            src + " — check logs/ startup for a configuration error", "HC-10.13")
    # the same setting in several changed files: the last one (merge order) wins
    pending = list(dict(re.findall(r"^\s+(\S+)\s+= (.*?) — running value from a file changed since the start", text, re.M)).items())
    if pending:
        add("info", "config",
            f"{len(pending)} restart-only setting(s) run a value from a file changed since the server started — if the value is new, it is not live until a restart: " +
            ", ".join(f"{k} = {v}" for k, v in pending[:6]),
            src, "HC-10.14")


def aggregated_zk_checks(base: str, add) -> None:
    mins = read_jsonl(first(AZL_MIN + "_*.jsonl", base))
    if mins:
        by_host = {}
        for r in mins:
            by_host.setdefault(r.get("hostname") or "", []).append(r)
        where = lambda r: f" on {r['hostname']}" if r.get("hostname") else ""
        slow = [r for r in mins if (num(r.get("ops")) or 0) > 0 and (num(r.get("avg_latency_us")) or 0) >= 100_000]
        if slow:
            w = max(slow, key=lambda r: num(r.get("avg_latency_us")) or 0)
            add("warning", "keeper",
                f"Keeper requests averaged ≥ 100 ms in {len(slow)} minute(s) of the last day (normal is about 10–20 ms) — worst {round((num(w.get('avg_latency_us')) or 0) / 1000)} ms at {w.get('time')}{where(w)}",
                f"{AZL_MIN} avg_latency_us (weighted, standalone requests)", "HC-3.21/P-65")
        loss = [r for r in mins if (num(r.get("loss_failures")) or 0) > 0]
        if loss:
            add("warning", "keeper",
                f"Keeper connection loss / session expired / timeout answers in {len(loss)} minute(s): {count_h(sum(num(r.get('loss_failures')) or 0 for r in loss))} requests, first {loss[0].get('time')}{where(loss[0])}, last {loss[-1].get('time')}{where(loss[-1])}",
                f"{AZL_MIN} loss_failures — the minutes to match with text_log_keeper_1_day", "HC-3.21/P-57")
        if len(by_host) >= 2:
            # Compare each replica with its peers IN THE SAME MINUTES: a
            # replica that only existed during a slow spell is not "the slow
            # one" if its peers were as slow then. Needs at least 5 shared
            # minutes; otherwise no replica-specific attribution is made.
            lat = {}  # minute -> {host: latency}
            for h, rs in by_host.items():
                for r in rs:
                    if (num(r.get("ops")) or 0) > 0:
                        lat.setdefault(r.get("time"), {})[h] = num(r.get("avg_latency_us")) or 0
            for h in by_host:
                mine, peers = [], []
                for minute, per in lat.items():
                    if h in per and len(per) >= 2:
                        mine.append(per[h])
                        peers.append(_median([v for k, v in per.items() if k != h]))
                if len(mine) < 5:
                    continue
                m, others = _median(mine), _median(peers)
                if m >= 50_000 and m >= 10 * max(others, 1):
                    add("warning", "keeper",
                        f"One replica's Keeper requests are slow: {h} median {round(m / 1000)} ms per minute against {round(others / 1000, 1)} ms on its peers in the same {len(mine)} minutes — that replica's session or the Keeper member it is on, not Keeper as a whole",
                        f"{AZL_MIN} per hostname, matching minutes only; zookeeper_connection.host names the member", "HC-3.21/P-65")
        for h, rs in by_host.items():
            ops = [num(r.get("ops")) or 0 for r in rs]
            base_ops = _median(ops)
            peak = max(rs, key=lambda r: num(r.get("ops")) or 0)
            p = num(peak.get("ops")) or 0
            if p >= 10_000 and p >= 10 * max(base_ops, 1):
                add("info", "keeper",
                    f"Keeper request burst: {count_h(p)} requests in the minute {peak.get('time')}{where(peak)} against a median of {count_h(base_ops)} a minute — a restart (every table re-reads its parts) or several replicas reloading at once",
                    f"{AZL_MIN} ops; restarts in text_log_keeper_1_day / execution_log uptime", "HC-3.21/P-64")
    hours = read_jsonl(first(AZL_HOUR + "_*.jsonl", base))
    if hours:
        comp = Counter()
        comp_hour = {}
        for r in hours:
            n = (num(r.get("ops")) or 0) + (num(r.get("in_multi")) or 0)
            c = r.get("component") or "(none)"
            comp[c] += n
            comp_hour.setdefault(c, Counter())[r.get("time")] += n
        total = sum(comp.values())
        if total:
            add("info", "keeper",
                "Keeper requests by ClickHouse component over two days: " + ", ".join(f"{c} {100 * n / total:.0f}%" for c, n in comp.most_common(5)) + f" of {count_h(total)}",
                f"{AZL_HOUR} ops + in_multi per component", "HC-3.22")
            top, n = comp.most_common(1)[0]
            # Hours with no requests from this component have no row: count
            # them as 0 across the file's range, or a component that only
            # exists in the incident hour has typical == peak.
            seen = sorted({d for d in (parse_dt(r.get("time")) for r in hours) if d})
            if seen:
                span = int((seen[-1] - seen[0]).total_seconds() // 3600) + 1
                by_hour = {parse_dt(k): v for k, v in comp_hour[top].items() if parse_dt(k)}
                series = [by_hour.get(seen[0] + timedelta(hours=i), 0) for i in range(span)]
            else:
                series = list(comp_hour[top].values())
            peak, typical = max(series), _median(series)
            if n >= 0.6 * total and peak >= 100_000 and peak >= 10 * max(typical, 1):
                # The largest single-replica contribution (cloud rows are summed
                # over replicas): names one replica-hour, not who sent the whole.
                cand = [r for r in hours if r.get("component") == top and r.get("busiest_replica")]
                big = max(cand, key=lambda r: num(r.get("busiest_replica_ops")) or 0) if cand else None
                on = (f"; its largest single-replica hour: {count_h(big.get('busiest_replica_ops'))} {big.get('operation')} requests from "
                      f"{big.get('busiest_replica')} at {big.get('time')}") if big else ""
                add("warning", "keeper",
                    f"{top} sends {100 * n / total:.0f}% of all Keeper requests, peaking at {count_h(peak)} an hour against a typical {count_h(typical)}{on} — a background task looping on Keeper",
                    f"{AZL_HOUR} component × operation per hour; {AZL_PATHS} for the path", "HC-3.22/P-68")
        slow = sorted((r for r in hours if (num(r.get("ops")) or 0) >= 100 and (num(r.get("avg_latency_us")) or 0) >= 1_000_000),
                      key=lambda r: -(num(r.get("avg_latency_us")) or 0))
        if slow:
            add("warning", "keeper",
                "Keeper operations averaging ≥ 1 s in an hour: " + "; ".join(f"{r.get('operation')} from {r.get('component')} {round((num(r.get('avg_latency_us')) or 0) / 1e6, 1)} s at {r.get('time')}" for r in slow[:3]),
                f"{AZL_HOUR} avg_latency_us (weighted, standalone requests)", "HC-3.22/P-66/P-67")
        # the errors map covers standalone requests AND sub-requests inside Multi
        rem = sum((num(r.get("ops")) or 0) + (num(r.get("in_multi")) or 0) for r in hours if r.get("operation") in AZL_REMOVES)
        rem_nonode = sum(num((r.get("errors") or {}).get("ZNONODE")) or 0 for r in hours if r.get("operation") in AZL_REMOVES)
        if rem >= 1_000_000 and rem_nonode >= 0.5 * rem:
            add("warning", "keeper",
                f"{100 * rem_nonode / rem:.0f}% of {count_h(rem)} Keeper removes answered ZNONODE — replicas deleting the same records (dedup cleanup), each failed delete still costs Keeper a commit",
                f"{AZL_HOUR} errors on Remove / TryRemove / RemoveRecursive", "HC-3.22/P-62")
    paths = read_jsonl(first(AZL_PATHS + "_*.jsonl", base))
    if paths:
        label = lambda r: r.get("path") or r.get("shape") or "?"
        total = sum(num(r.get("ops")) or 0 for r in paths)
        for r in sorted(paths, key=lambda r: -(num(r.get("net_creates")) or 0)):
            net, cr, rm = num(r.get("net_creates")) or 0, num(r.get("creates")) or 0, num(r.get("removes")) or 0
            if net >= 1_000_000 and cr >= 10 * max(rm, 1):
                # Successful requests, but still a request balance: one
                # RemoveRecursive deletes a subtree. The znode count is the
                # independent evidence, when the Keeper files carry it.
                znodes = [f"{k['member']} {count_h(k['znodes'])}" for k in znode_counts(base)]
                ev = ("keeper/<member>.txt zk_znode_count: " + ", ".join(znodes[:4])) if znodes else "confirm with zk_znode_count in keeper/<member>.txt (not in this bundle)"
                add("warning", "keeper",
                    f"Successful creates far above removes under {label(r)}: {count_h(cr)} created, {count_h(rm)} removed in a day (+{count_h(net)} requests) — consistent with znodes piling up, which grows Keeper's memory and snapshot",
                    f"{AZL_PATHS} creates / removes (a request balance: a RemoveRecursive deletes a subtree); {ev}", "HC-3.23/P-63")
                break
        if total:
            top = max(paths, key=lambda r: num(r.get("ops")) or 0)
            t = num(top.get("ops")) or 0
            if t >= 0.5 * total and t >= 1_000_000:
                im = num(top.get("in_multi")) or 0
                rd = num(top.get("reads")) or 0
                # the read-storm reading needs reads or sub-requests, not just the name
                objects = "/_objects" in label(top) and (im >= 0.5 * t or rd >= 0.5 * t)
                add("warning", "keeper",
                    f"{label(top)} takes {100 * t / total:.0f}% of the requests on the busiest Keeper paths ({count_h(t)} in a day, {100 * im / max(t, 1):.0f}% inside Multi)"
                    + (" — parts with very many files being loaded from object-storage metadata" if objects else ""),
                    f"{AZL_PATHS} ops / in_multi / raw_paths", "HC-3.23/P-64" if objects else "HC-3.23")
        rm_all = sum(num(r.get("removes")) or 0 for r in paths)
        rm_dedup = sum(num(r.get("removes")) or 0 for r in paths if label(r).endswith(AZL_DEDUP))
        if rm_all >= 1_000_000 and rm_dedup >= 0.5 * rm_all:
            add("warning", "keeper",
                f"Insert-deduplication records take {100 * rm_dedup / rm_all:.0f}% of Keeper removes ({count_h(rm_dedup)} in a day) — many small inserts, each leaving a block hash that every replica then cleans up",
                f"{AZL_PATHS} removes on …/blocks, …/async_blocks, …/deduplication_hashes", "HC-3.23/P-62")


def analyse(base: str):
    out = {"bundle": os.path.basename(os.path.normpath(base)), "findings": [], "notes": []}
    findings = out["findings"]

    def add(sev, area, msg, evidence, check=""):
        findings.append({"severity": sev, "area": area, "message": msg, "evidence": evidence, "check": check})

    files = inventory(base)
    out["files"] = files
    out["mode"] = detect_mode(base, files)

    m = RUN_NAME_RE.search(out["bundle"])
    run_ts = datetime.strptime(m.group(1), "%Y%m%d_%H%M%S") if m else None
    out["collected_at"] = run_ts.isoformat(sep=" ") if run_ts else None

    ver_rows = read_jsonl(first("system.version_*.jsonl", base))
    out["version"] = ver_rows[0].get("version") if ver_rows else None

    empty = [f["file"] for f in files if f.get("rows") == 0]
    out["empty_files"] = empty
    trunc = [f for f in files if f.get("truncated")]
    for f in trunc:
        add("info", "logs", "log file is tail-truncated; first surviving line is not the start", f["truncated"], "HC-0")

    # ---- coverage from query_log_details
    ql = read_jsonl(first("system.query_log_details_7_days_*.jsonl", base))
    if ql:
        times = [parse_dt(r.get("time")) for r in ql]
        times = [t for t in times if t]
        if times:
            out["query_log_window"] = {"from": min(times).isoformat(sep=" "), "to": max(times).isoformat(sep=" "),
                                       "hour_buckets": len(set(times))}
    tl = read_jsonl(first("system.text_log_2*.jsonl", base))  # not the histogram / keeper-marker files
    if tl:
        ts = [parse_dt(r.get("event_time")) for r in tl]
        ts = [t for t in ts if t]
        if ts:
            out["text_log_window"] = {"rows": len(tl), "from": min(ts).isoformat(sep=" "), "to": max(ts).isoformat(sep=" ")}
            if len(tl) >= 2000:
                add("info", "logs", "system.text_log slice hit the 2000-row cap; it covers only "
                    f"{min(ts)} → {max(ts)} — do not conclude absence of errors for the full day", f"{len(tl)} rows", "HC-11.4")

    # ---- alerts
    alerts = None
    summ = os.path.join(base, "alerts_summary.json")
    if os.path.exists(summ):
        with open(summ, encoding="utf-8") as fh:
            s = json.load(fh)
        alerts = [{"name": r["name"], "severity": r.get("severity"), "state": r.get("state"),
                   "instances": r.get("instance_count", 0)} for r in s.get("rules", [])]
    else:
        data = load_dashboard_data(base)
        if data and isinstance(data.get("alerts"), list):
            alerts = []
            for a in data["alerts"]:
                rows = a.get("rows") or []
                state = "error" if a.get("error") else ("skipped" if a.get("skipped") else ("fired" if rows else "clean"))
                alerts.append({"name": a.get("name"), "severity": a.get("severity"), "state": state, "instances": len(rows)})
    out["alerts"] = alerts
    for a in alerts or []:
        if a["state"] == "fired":
            add(a["severity"] or "warning", "alerts", f"alert `{a['name']}` fired ({a['instances']} instance(s))",
                "dashboard.html DATA.alerts / alerts_summary.json", "HC-1")
        elif a["state"] == "error":
            add("info", "alerts", f"alert `{a['name']}` could not run (not a finding — rule error/grant/version)", "", "HC-0")

    # ---- crash log
    crash = read_jsonl(first("system.crash_log_*.jsonl", base))
    if crash:
        add("critical", "availability", f"{len(crash)} crash_log row(s) — server received a fatal signal",
            "; ".join(f"{r.get('event_time')} signal {r.get('signal')} v{r.get('version')}" for r in crash[:3]), "HC-1.1")

    # ---- SharedMergeTree? Read once: the replicas reading below, the coverage
    # note and the per-host checks all depend on it. cloud_mode = 1 is the
    # server's own flag; Shared* engines are the fallback for a bundle whose
    # settings file is missing.
    st_rows = read_jsonl(first("system.settings_*.jsonl", base))
    cloud_mode = any(r.get("name") == "cloud_mode" and str(r.get("value")) in ("1", "true") for r in st_rows)
    tb = read_jsonl(first("system.tables_*.jsonl", base))
    shared_tables = [r for r in tb if str(r.get("engine", "")).startswith("Shared")]
    is_smt = cloud_mode or bool(shared_tables)

    # ---- replicas / replication queue
    # Cloud: every request runs with skip_unavailable_shards = 1, so a replica
    # that was down is silently absent from every per-replica file instead of
    # failing them. system.replicas_answered names it exactly: a reply's
    # _shard_num is the position of the configured host that sent it, so no
    # host-name matching is involved.
    answered = read_jsonl(first("system.replicas_answered_*.jsonl", base))
    missing = [r.get("host_name") or r.get("host_address") or f"position {r.get('pos')}" for r in answered
               if str(r.get("answered")) in ("0", "false", "False")]
    if missing:
        add("warning", "coverage",
            f"{len(missing)} of {len(answered)} replica(s) did not answer this collection: {', '.join(missing[:8])}"
            + (" …" if len(missing) > 8 else "")
            + " — their rows are missing from every per-replica file (part_log, query_log, metric_log, replicas, …); say so before reading any per-replica absence as health",
            "system.replicas_answered (answered = 0, matched by cluster position)", "HC-0")
    reps = read_jsonl(first("system.replicas_*.jsonl", base))
    # Cloud collections from v0.7 carry hostName(): one row per table PER
    # REPLICA, problem rows first, at most 200 per host.
    per_host = bool(reps) and "hostname" in reps[0]

    def rep_host(r):
        return f" on {r.get('hostname')}" if per_host else ""

    ro = [r for r in reps if num(r.get("is_readonly")) == 1]
    if ro:
        # Per-host files repeat a table once per replica: count tables and
        # rows separately so five hosts × one table does not read as five.
        ro_tables = len({(r.get("database"), r.get("table")) for r in ro})
        add("critical", "replication",
            f"{ro_tables} replicated table(s) read-only" + (f" ({len(ro)} table rows across hosts)" if per_host and len(ro) != ro_tables else ""),
            "; ".join(f"{r.get('database')}.{r.get('table')}{rep_host(r)} session_expired={r.get('is_session_expired')}" for r in ro[:5]), "HC-1.4")
    delayed = [r for r in reps if (num(r.get("absolute_delay")) or 0) > 60]
    if delayed:
        worst = max(delayed, key=lambda r: num(r.get("absolute_delay")) or 0)
        if is_smt:
            # On SharedMergeTree there is no replication queue to be behind on:
            # inserts_in_queue is the number of level-0 parts this replica has
            # not fetched yet and absolute_delay the age of the oldest. The
            # count drops when a merge elsewhere covers those parts, so a
            # falling number is not proof the replica caught up.
            hosts = Counter(r.get("hostname") or "this replica" for r in delayed)
            behind = sorted(delayed, key=lambda r: -(num(r.get("inserts_in_queue")) or 0))[:3]
            out["smt_lag"] = {"rows": len(delayed), "hosts": len(hosts),
                              "worst": f"{worst.get('database')}.{worst.get('table')}{rep_host(worst)} {worst.get('absolute_delay')} s / {worst.get('inserts_in_queue')} parts behind"}
            add("warning", "replication",
                f"{len(delayed)} table row(s) with absolute_delay > 60 s on a SharedMergeTree cluster"
                + (f" across {len(hosts)} host(s)" if per_host else "") + " — parts not yet fetched by that replica",
                "inserts_in_queue = level-0 parts this replica has not fetched, absolute_delay = age of the oldest (falls when a merge elsewhere covers them — not proof of catch-up); most behind: "
                + "; ".join(f"{r.get('database')}.{r.get('table')}{rep_host(r)} {r.get('inserts_in_queue')} parts, {r.get('absolute_delay')} s"
                            + (f", oldest {r.get('oldest_part_to_get')} written {r.get('inserts_oldest_time')}" if r.get("oldest_part_to_get") else "") for r in behind)
                + (" · per host: " + ", ".join(f"{h}={c}" for h, c in hosts.most_common(6)) if per_host else ""),
                "HC-3.1/P-59")
        else:
            add("warning", "replication", f"{len(delayed)} table(s) with absolute_delay > 60 s",
                f"max {worst.get('absolute_delay')} s on {worst.get('database')}.{worst.get('table')}{rep_host(worst)} queue_size={worst.get('queue_size')}", "HC-3.1")
    if per_host:
        rows_by_host = Counter(r.get("hostname") for r in reps)
        capped = [h for h, c in rows_by_host.items() if c == 200]
        if capped:
            out["notes"].append(f"system.replicas keeps 200 rows per host (problem rows first); {len(capped)} host(s) hit the cap, so their delayed/queued lists above are the worst 200 rows, not all of them — the replicated-table count is in system.tables")
    rq = read_jsonl(first("system.replication_queue_*.jsonl", base))
    if rq:
        by_type = Counter(r.get("type") for r in rq)
        with_exc = sum(1 for r in rq if r.get("last_exception"))
        big = {t: c for t, c in by_type.items() if c > 60}
        if with_exc or big:
            add("warning", "replication", f"replication queue: {len(rq)} entries, {with_exc} with last_exception",
                ", ".join(f"{t}={c}" for t, c in by_type.most_common(5)), "HC-3.4")

    # ---- disks
    disks = read_jsonl(first("system.disks_*.jsonl", base))
    # Which disks actually hold user data: the disks named by the storage
    # policies that user tables are on. A disk outside that set is not
    # capacity for user data — on a managed service it is the local
    # filesystem cache, sized to be filled, which read as a critical on every
    # healthy bundle (measured: 14.7 % free on a healthy Cloud replica, while
    # its user tables were on an object-storage policy). The test is the
    # evidence in the bundle, not the collection mode: `-mode cloud` is a
    # query layout and may be pointed at a self-managed cluster, where a hot
    # local data disk alongside an object-storage tier must still be critical.
    # No policy evidence in the bundle (either file missing, or no user table
    # declares a policy) means every disk is judged — absence of evidence must
    # not turn into silence. Mirrors alerts/disk_space_low.yaml.
    pol = read_jsonl(first("system.storage_policies_*.jsonl", base))
    user_policies = {r.get("storage_policy") for r in tb
                     if r.get("storage_policy") and r.get("database") not in SYSTEM_DBS}
    data_disks = {d for r in pol if r.get("policy_name") in user_policies
                  for d in (r.get("disks") or []) if d}
    for d in disks:
        pct = num(d.get("free_pct"))
        if pct is None:
            continue
        if data_disks and d.get("name") not in data_disks:
            where = f"free {d.get('free_space')} of {d.get('total_space')}"
            if pct < 5:
                add("warning", "disk", f"disk `{d.get('name')}` only {pct}% free — it holds no user data, but that little headroom still bites",
                    f"{where}; no user table's storage policy uses this disk, so it is not data capacity — on a managed service it is the filesystem cache, which also holds temporary files for merges and spilled sorts", "HC-4.1")
            elif pct < 15:
                add("info", "disk", f"disk `{d.get('name')}` {pct}% free — holds no user data, so not a capacity finding",
                    f"{where}; no user table's storage policy uses this disk (on a managed service: the filesystem cache, sized to be filled). The data disks are the ones in the policies — judge capacity from those", "HC-4.1")
            continue
        # Same severity as alerts/disk_space_low.yaml and HC-4.1: below 15 % is
        # critical (merges need headroom, inserts fail with 243 and replicas go
        # read-only before the disk is actually full); below 5 % the dashboard
        # also paints the disk red, so say it in the message.
        if pct < 5:
            add("critical", "disk", f"disk `{d.get('name')}` only {pct}% free — critically low, inserts can already fail", f"free {d.get('free_space')} of {d.get('total_space')}", "HC-4.1")
        elif pct < 15:
            add("critical", "disk", f"disk `{d.get('name')}` {pct}% free (< 15%, alert disk_space_low)", f"free {d.get('free_space')} of {d.get('total_space')}", "HC-4.1")

    # ---- parts
    parts = read_jsonl(first("system.parts_*.jsonl", base))
    active = [p for p in parts if num(p.get("active")) == 1]
    per_part = Counter()
    l0 = Counter()
    rows_sum = Counter()
    bytes_by_db = Counter()
    for p in active:
        key = (p.get("database"), p.get("table"), p.get("partition_id"))
        per_part[key] += 1
        if num(p.get("level")) == 0:
            l0[key] += 1
        rows_sum[key] += num(p.get("rows")) or 0
        bytes_by_db[p.get("database")] += num(p.get("bytes_on_disk")) or 0
    out["active_parts"] = len(active)
    top = [(k, c) for k, c in per_part.most_common(10)]
    out["top_partitions"] = [{"database": k[0], "table": k[1], "partition_id": k[2], "parts": c,
                              "l0_parts": l0[k], "avg_rows": int(rows_sum[k] / c) if c else 0} for k, c in top]
    for k, c in top:
        if k[0] in SYSTEM_DBS:
            continue
        if c > 300:
            sev = "critical" if c >= 1000 else "warning"
            add(sev, "parts", f"{k[0]}.{k[1]} partition '{k[2]}' has {c} active parts (alert threshold 300)",
                f"level-0 parts {l0[k]}, avg rows/part {int(rows_sum[k] / c)}", "HC-2.1")
        elif l0[k] > 100:
            add("warning", "parts", f"{k[0]}.{k[1]} partition '{k[2]}' has {l0[k]} unmerged level-0 parts",
                f"{c} active parts total", "HC-2.2")
        if c >= 100 and rows_sum[k] / c < 10000:
            add("warning", "parts", f"{k[0]}.{k[1]} partition '{k[2]}': tiny parts (avg {int(rows_sum[k] / c)} rows over {c} parts) — small inserts",
                "system.parts rows/active part", "HC-2.3")
    huge = [p for p in active if (num(p.get("bytes_on_disk")) or 0) > 150 * GIB]
    if huge:
        add("warning", "parts", f"{len(huge)} active part(s) above 150 GiB (will not be merged further)",
            "; ".join(f"{p.get('database')}.{p.get('table')} {p.get('name')} {human(p.get('bytes_on_disk'))}" for p in huge[:3]), "HC-2.9")
    if bytes_by_db:
        total = sum(bytes_by_db.values())
        ranked = bytes_by_db.most_common(3)
        out["bytes_by_database_top3"] = [{"database": d, "bytes": b, "human": human(b)} for d, b in ranked]
        sysb = bytes_by_db.get("system", 0)
        if total and sysb / total > 0.2 and sysb > 5 * GIB:
            add("warning", "disk", f"`system` database holds {human(sysb)} ({sysb * 100 // total}% of active parts) — log tables without TTL?",
                "system.parts by database", "HC-4.4")

    # ---- detached parts
    det = read_jsonl(first("system.detached_parts_*.jsonl", base))
    if det:
        reasons = Counter(r.get("reason") for r in det)
        broken = sum(c for r, c in reasons.items() if r and "broken" in str(r))
        add("warning" if broken else "info", "parts", f"{len(det)} detached part(s)",
            ", ".join(f"{r or '(empty)'}={c}" for r, c in reasons.most_common()), "HC-2.11")

    # ---- merges / mutations
    merges = read_jsonl(first("system.merges_*.jsonl", base))
    for mg in merges:
        el = num(mg.get("elapsed")) or 0
        if el > 3600 and (num(mg.get("progress")) or 0) < 0.5:
            add("warning", "merges", f"merge on {mg.get('database')}.{mg.get('table')} running {int(el // 60)} min at {round((num(mg.get('progress')) or 0) * 100)}%",
                f"num_parts={mg.get('num_parts')} memory={human(mg.get('memory_usage'))} is_mutation={mg.get('is_mutation')}", "HC-2.5")
    muts = read_jsonl(first("system.mutations_*.jsonl", base))
    if muts:
        # `finished_mutations_to_keep` (default 100) means the file also holds
        # completed mutations, so a plain row count crosses the >100 threshold on
        # retention alone. Count only rows with work left, the same way HC-8.1
        # below does — `number_of_mutations_to_throw` counts unfinished ones too.
        pending = [r for r in muts if (num(r.get("parts_to_do")) or 0) > 0]
        per_table = Counter((r.get("database"), r.get("table")) for r in pending)
        # Loop variables leak into the function scope in Python, so these are
        # named mdb/mtbl rather than db/tb: `tb` holds system.tables for the
        # rest of analyse(), and a single unfinished mutation here used to
        # rebind it to a table NAME — every later `r.get(...)` over it then
        # raised AttributeError and the whole pre-pass produced nothing.
        for (mdb, mtbl), c in per_table.most_common(5):
            if c > 100:
                add("critical" if c >= 900 else "warning", "mutations", f"{mdb}.{mtbl} has {c} pending mutations (throws at number_of_mutations_to_throw, default 1000)",
                    f"{len(muts) - len(pending)} finished mutations in the file excluded", "HC-8.2")
        if run_ts:
            for r in muts:
                ct = parse_dt(r.get("create_time"))
                todo = num(r.get("parts_to_do")) or 0
                if ct and todo > 0 and (run_ts - ct).total_seconds() > 3 * 3600:
                    add("warning", "mutations", f"mutation {r.get('mutation_id')} on {r.get('database')}.{r.get('table')} pending {int((run_ts - ct).total_seconds() // 3600)} h, parts_to_do={todo}",
                        f"command: {str(r.get('command'))[:120]}", "HC-8.1")

    # ---- errors
    errs = read_jsonl(first("system.errors_*.jsonl", base))
    errs_sorted = sorted(errs, key=lambda r: -(num(r.get("value")) or 0))
    out["top_errors"] = [{"code": num(r.get("code")), "name": r.get("name"), "count": num(r.get("value")),
                          "last": r.get("last_error_time")} for r in errs_sorted[:10]]
    for r in errs_sorted[:20]:
        code = num(r.get("code"))
        if code in (241, 173, 242, 999, 243, 252, 202, 49, 40, 226, 246):
            add("warning" if code not in (173, 243) else "critical", "errors",
                f"{r.get('name')} ({code}) counted {r.get('value')} times since server start",
                f"last at {r.get('last_error_time')}", "HC-1.5/HC-5.3")

    # ---- query_log exceptions (dedupe the LEFT ARRAY JOIN duplication) + hourly timeline
    timeline = {}  # hour -> signals

    def tl(h):
        return timeline.setdefault(h, {"queries": 0, "exceptions": 0, "codes": Counter(), "new_parts": 0,
                                       "merges": 0, "failed_bg": Counter(), "zk_hw": 0, "zk_tx": None,
                                       "mv_failed": 0})

    if ql:
        seen = set()
        exc = Counter()
        total = 0
        for r in ql:
            key = (r.get("time"), r.get("query_kind"), r.get("type"), r.get("user"), r.get("interface"),
                   r.get("normalized_query_hash"), r.get("exception_code"))
            if key in seen:
                continue
            seen.add(key)
            c = num(r.get("count")) or 0
            if r.get("type") == "QueryStart":
                continue
            total += c
            code = num(r.get("exception_code")) or 0
            h = hour_key(r.get("time"))
            if h:
                t = tl(h)
                t["queries"] += c
                if code:
                    t["exceptions"] += c
                    t["codes"][code] += c
            if code:
                exc[code] += c
        out["query_log"] = {"queries": total, "exceptions": sum(exc.values()),
                            "top_exception_codes": [{"code": c, "name": ERROR_NAMES.get(c, "?"), "count": n} for c, n in exc.most_common(8)]}
        if total and sum(exc.values()) / total > 0.05:
            add("warning", "queries", f"{sum(exc.values())} of {total} queries failed ({sum(exc.values()) * 100 // total}%)",
                ", ".join(f"{ERROR_NAMES.get(c, c)}={n}" for c, n in exc.most_common(5)), "HC-6.1")
        if exc.get(202, 0) > 10:
            add("warning", "queries", f"TOO_MANY_SIMULTANEOUS_QUERIES (202) × {exc[202]}", "query_log_details", "HC-6.2")
        if exc.get(252, 0):
            add("warning", "inserts", f"TOO_MANY_PARTS (252) × {exc[252]} — inserts rejected", "query_log_details", "HC-2.1")
        if exc.get(999, 0) or exc.get(319, 0) or exc.get(571, 0):
            add("warning", "keeper", f"Keeper-dependent failures in query_log: 999 × {exc.get(999, 0)}, 319 UNKNOWN_STATUS_OF_INSERT × {exc.get(319, 0)}, 571 DATABASE_REPLICATION_FAILED × {exc.get(571, 0)}",
                "see the incident timeline for the hours", "HC-3.8/P-57")
        if exc.get(107, 0) > 10:
            add("warning", "storage", f"FILE_DOESNT_EXIST (107) × {exc[107]} — parts whose files/blobs cannot be read (stale metadata on object storage after an incident, or missing files)",
                "query_log_details by table; check system.disks.type and blob_storage_log", "P-58")
        if exc.get(57, 0) > 50:
            add("info", "ddl", f"TABLE_ALREADY_EXISTS (57) × {exc[57]} — if the messages say 'UUID collision' on .tmp.inner_id tables this is Replicated-database DDL replay after a Keeper session loss",
                "distributed_ddl_queue, query_log Create rows with empty user", "P-57")

    # ---- part_log: merges stalled / failing background operations per hour
    pl_rows = read_jsonl(first("system.part_log_*_days_*.jsonl", base))
    # Servers below 23.11 get the root part_log collector, which aggregates in
    # 12-hour buckets; the stalled-merge rule (NewPart > 100 with zero merges in
    # an HOUR) is meaningless on those rows, so detect the width first.
    pl_hours = {parse_dt(r.get("time")).hour for r in pl_rows if parse_dt(r.get("time"))}
    ver = tuple(int(x) for x in re.findall(r"\d+", out.get("version") or "")[:2]) if out.get("version") else ()
    old_server = bool(ver) and ver < (23, 11)  # the root part_log collector (12-hour buckets) is selected below 23.11
    pl_12h = bool(pl_rows) and (old_server or (pl_hours <= {0, 12} and len({parse_dt(r.get("time")) for r in pl_rows if parse_dt(r.get("time"))}) > 1))
    if pl_12h:
        out["notes"].append("part_log is aggregated in 12-hour buckets (server < 23.11): the hourly stalled-merge check is skipped; merges/new-parts columns in the timeline are 12-hour totals")
    if pl_rows:
        for r in pl_rows:
            h = hour_key(r.get("time"))
            if not h:
                continue
            t = tl(h)
            c = num(r.get("count")) or 0
            et = r.get("event_type")
            err = num(r.get("error")) or 0
            if et == "NewPart":
                t["new_parts"] += c
            elif et == "MergeParts" and not err:
                t["merges"] += c
            if err:
                t["failed_bg"][(et, err)] += c
        stalled = [] if pl_12h else sorted(h for h, t in timeline.items() if t["new_parts"] > 100 and t["merges"] == 0)
        if stalled:
            # HC-2.12: critical from three CONSECUTIVE hours, not three isolated ones
            run = best = 1
            for a, b in zip(stalled, stalled[1:]):
                da, db = datetime.strptime(a, "%Y-%m-%d %H:%M"), datetime.strptime(b, "%Y-%m-%d %H:%M")
                run = run + 1 if (db - da).total_seconds() == 3600 else 1
                best = max(best, run)
            add("critical" if best >= 3 else "warning", "merges",
                f"{len(stalled)} hour(s) with inserts (NewPart > 100) and zero completed merges — merges were not running",
                "hours: " + ", ".join(stalled[:8]) + (" …" if len(stalled) > 8 else ""), "HC-2.12/P-57")
        # same rule as alerts/background_operation_failures.yaml: > 50 failures of one
        # (event_type, code) within ONE hour — never summed across hours
        bg_hours = []
        for h in sorted(timeline):
            for (et, err), v in timeline[h]["failed_bg"].items():
                if v > 50:
                    bg_hours.append((h, et, err, v))
        if bg_hours:
            worst = sorted(bg_hours, key=lambda x: -x[3])[:5]
            add("warning", "merges", f"background operations failing repeatedly in {len({x[0] for x in bg_hours})} hour(s) (part_log, > 50 of one kind in an hour)",
                "; ".join(f"{h} {et} code {err} {ERROR_NAMES.get(err, '')} × {v}" for h, et, err, v in worst), "HC-2.5")

    # ---- metric_log_coordination: Keeper hardware exceptions per hour, read-only replicas, S3 errors
    mlc = read_jsonl(first("system.metric_log_coordination_3_days_*.jsonl", base))
    mlc_has_zk = bool(mlc) and ZK_HW_COL in mlc[0] and ZK_TX_COL in mlc[0]
    if mlc and not mlc_has_zk:
        out["notes"].append("metric_log_coordination has no ZooKeeper counter columns on this version — Keeper signals taken from metric_log_7_days")
    if mlc:
        cols = set(mlc[0].keys())
        for r in mlc:
            h = hour_key(r.get("time"))
            if not h or not mlc_has_zk:
                continue
            t = tl(h)
            t["zk_hw"] = num(r.get(ZK_HW_COL)) or 0
            t["zk_tx"] = num(r.get(ZK_TX_COL))
        ro_col = "max(CurrentMetric_ReadonlyReplica)"
        if ro_col in cols:
            ro_hours = sorted(hour_key(r.get("time")) for r in mlc if (num(r.get(ro_col)) or 0) > 0)
            if ro_hours:
                add("warning", "replication", f"read-only replicas present in {len(ro_hours)} hour(s) (metric_log ReadonlyReplica max > 0)",
                    f"first {ro_hours[0]}, last {ro_hours[-1]}", "HC-1.4")
        s3_cols = [c for c in cols if c.startswith("sum(ProfileEvent_") and ("S3" in c or "ObjectStorage" in c or "AzureBlobStorage" in c) and c.endswith("Errors)")]
        s3_err = {c: sum(num(r.get(c)) or 0 for r in mlc) for c in s3_cols}
        s3_err = {c: v for c, v in s3_err.items() if v}
        if s3_err:
            add("warning", "storage", "object-storage request errors in metric_log",
                ", ".join(f"{c[len('sum(ProfileEvent_'):-1]}={v}" for c, v in sorted(s3_err.items(), key=lambda kv: -kv[1])[:5]), "HC-4.10")

    if not mlc_has_zk:
        # older bundles, or a coordination file without the Keeper columns: fall back to the fixed-column aggregate
        for r in read_jsonl(first("system.metric_log_7_days_*.jsonl", base)):
            h = hour_key(r.get("time"))
            if h:
                tl(h)["zk_hw"] = num(r.get("zk_hw_exceptions")) or 0
                tl(h)["zk_tx"] = num(r.get("zk_transactions"))

    # ---- Keeper health test (HC-3.8): hardware exceptions AND transactions vs the 7-day median, per hour
    # The median is taken from metric_log_7_days whenever it exists; the 3-day
    # coordination file only supplies the per-hour signals. Without the 7-day
    # file, fall back to whatever hours are known.
    #
    # On cloud bundles this baseline is cluster-wide: the collector's
    # metric_log_7_days query groups by hour alone, so every replica's hours
    # are pooled. alerts/keeper_health.yaml groups by hostName() and will
    # report a different percentage for the same hour — and an outage on one
    # replica can stay invisible here. Do not present this verdict as
    # per-replica.
    ml7 = read_jsonl(first("system.metric_log_7_days_*.jsonl", base))
    tx_vals = sorted(num(r.get("zk_transactions")) or 0 for r in ml7) if ml7 else \
        sorted(t["zk_tx"] for t in timeline.values() if t["zk_tx"] is not None)
    tx_med = tx_vals[len(tx_vals) // 2] if tx_vals else 0
    tx_hours = [h for h, t in timeline.items() if t["zk_tx"] is not None]
    edge_hours = {min(tx_hours), max(tx_hours)} if tx_hours else set()  # partial buckets at both ends of the window
    for h, t in timeline.items():
        pct = (100 * t["zk_tx"] / tx_med) if (t["zk_tx"] is not None and tx_med) else None  # unrounded for the test
        t["tx_pct"] = round(pct) if pct is not None else None  # rounded only for display
        if pct is None:
            t["keeper"] = "exceptions, no traffic baseline" if t["zk_hw"] > 1000 else ""
        elif t["zk_hw"] > 1000 and pct < 50:
            t["keeper"] = "UNAVAILABLE"
        elif t["zk_hw"] > 1000:
            t["keeper"] = "blip"
        elif pct < 10 and h not in edge_hours:
            t["keeper"] = "idle/disconnected"
        else:
            t["keeper"] = ""
    unavailable = sorted(h for h, t in timeline.items() if t["keeper"] == "UNAVAILABLE")
    blips = sorted(h for h, t in timeline.items() if t["keeper"] == "blip")
    if unavailable:
        peak = max(unavailable, key=lambda h: timeline[h]["zk_hw"])
        add("critical", "keeper", f"Keeper effectively unavailable in {len(unavailable)} hour(s): > 1000 hardware exceptions/h while Keeper transactions fell below 50 % of the 7-day median ({tx_med}/h); peak {timeline[peak]['zk_hw']} exceptions at {peak} with traffic at {timeline[peak]['tx_pct']} %",
            "hours: " + ", ".join(unavailable[:8]) + (" …" if len(unavailable) > 8 else "") + " — every 999/319/571/252 finding in these hours is downstream (alert keeper_health)", "HC-3.8/P-57")
    if blips:
        add("warning", "keeper", f"Keeper session lost and re-established in {len(blips)} hour(s) while traffic stayed normal (> 1000 hardware exceptions/h)",
            "hours: " + ", ".join(blips[:8]) + (" …" if len(blips) > 8 else "") + " — read text_log_keeper markers for the minute and the Keeper host (alert keeper_connection_blips)", "HC-3.8")
    tk = read_jsonl(first("system.text_log_keeper_1_day_*.jsonl", base))
    if tk:
        mk = Counter()
        for r in tk:
            mk[r.get("marker")] += num(r.get("count")) or 0
        conn = [r for r in tk if r.get("marker") == "connected"]
        ex = conn[-1].get("example") if conn else ""
        if mk.get("session_expired") or mk.get("reconnecting"):
            add("warning", "keeper", "Keeper session markers in text_log (last day): " + ", ".join(f"{k}={v}" for k, v in mk.most_common()),
                (f"last reconnect: {str(ex)[:160]}" if ex else ""), "HC-3.8")
    el = read_jsonl(first("system.error_log_7_days_*.jsonl", base))
    if el:
        by_code = Counter()
        for r in el:
            by_code[num(r.get("code"))] += num(r.get("errors")) or 0
            h = hour_key(r.get("time"))
            if h and num(r.get("code")) in (999, 242, 319, 571):
                tl(h)["codes"][num(r.get("code"))] += 0  # make the hour visible in the timeline
        top = by_code.most_common(6)
        out["error_log_top"] = [{"code": c, "name": ERROR_NAMES.get(c, "?"), "count": n} for c, n in top]

    # ---- query_views_log: materialized-view execution
    #
    # Reading rules that shape every check below (verified on 26.7; see P-36):
    #   * By default an MV that throws FAILS the parent INSERT. query_log then
    #     carries the failure ("… while pushing to view db.mv"), and the server
    #     writes an ExceptionWhileProcessing row for EVERY view in the pipeline
    #     with that same message — so rows tie, and only the message says which
    #     view threw. Row counts across siblings are one failed INSERT counted
    #     once per view, not N failures.
    #   * Under materialized_views_ignore_errors = 1 the INSERT succeeds, only
    #     the throwing view gets an ExceptionWhileProcessing row, and text_log
    #     says "Error is ignored because the setting … is enabled".
    #   * written_rows on an ExceptionWhileProcessing row counts rows that never
    #     landed (the insert rolled back); only QueryFinish rows are real writes.
    #   * zero_write_executions is normal for a filtering MV. Only a view that
    #     STOPPED writing is evidence; a view that never wrote is a design (P-35).
    #   * A refreshable MV (REFRESH EVERY / AFTER) never writes query_views_log.
    qv = read_jsonl(first("system.query_views_log_3_days_*.jsonl", base))
    tbl_rows = tb
    refresh_re = re.compile(r"\bREFRESH\s+(EVERY|AFTER)\b", re.I)
    mv_tables = [r for r in tbl_rows if r.get("engine") == "MaterializedView"]
    # Refreshable MVs are excluded from the coverage gate: they do not fire on
    # insert, so their absence from query_views_log means nothing. Gov ships no
    # DDL, so there the exclusion cannot be made and the wording stays hedged.
    insert_mvs = [r for r in mv_tables if not refresh_re.search(str(r.get("create_table_query") or ""))]
    has_ddl = any(r.get("create_table_query") for r in tbl_rows)

    def view_label(r):
        # gov splits view_name into hashed database/table halves.
        if r.get("view_name") is not None:
            return str(r.get("view_name"))
        return f"{r.get('view_database', '?')}.{r.get('view_table', '?')}"

    if not qv and insert_mvs:
        refreshable = len(mv_tables) - len(insert_mvs)
        add("warning", "coverage",
            f"{len(insert_mvs)} insert-driven materialized view(s) exist but query_views_log is absent/empty"
            + (f" ({refreshable} refreshable MV(s) excluded — they never write it)" if refreshable else "")
            + (" — MV kind could not be told apart without DDL (gov)" if not has_ddl else ""),
            "possible causes: no INSERT hit those views in the window, log_query_views = 0, "
            "<query_views_log> not configured, or log_queries_min_type / log_queries_min_query_duration_ms "
            "filtering; either way 'no MV findings' here does NOT mean the MVs are healthy", "HC-0")
    elif qv:
        views = {}
        last_hour_global = None
        for r in qv:
            # The server writes QueryFinish / ExceptionWhileProcessing for views
            # (verified 26.7: no QueryStart rows). Skip them anyway, as the
            # query_log pass does — a start row carries no resource data.
            if r.get("status") == "QueryStart":
                continue
            v = views.setdefault(view_label(r), {
                "executions": 0, "zero_write": 0, "read": 0, "written": 0, "failures": 0,
                "codes": Counter(), "max_ms": 0, "hours": {}, "fail_hours": Counter(),
                "culprits": Counter(), "mem": [],
                "target": r.get("view_target") or r.get("target_table") or ""})
            ex = num(r.get("executions")) or 0
            zw = num(r.get("zero_write_executions")) or 0
            rd = num(r.get("read_rows")) or 0
            wr = num(r.get("written_rows")) or 0
            v["executions"] += ex
            v["max_ms"] = max(v["max_ms"], num(r.get("max_view_duration_ms")) or 0)
            code = num(r.get("exception_code")) or 0
            h = hour_key(r.get("time"))
            if h and (last_hour_global is None or h > last_hour_global):
                last_hour_global = h
            if r.get("status") == "ExceptionWhileProcessing":
                # Rows, bytes and zero-write counts on a failure row describe an
                # insert that rolled back: not counted as writes.
                v["failures"] += ex
                if code:
                    v["codes"][code] += ex
                if h:
                    v["fail_hours"][h] += ex
                # Every failure row's message names the view that threw; keep
                # ALL of them — two unrelated broken views name two culprits.
                m = re.search(r"while pushing to view (\S+)", str(r.get("exception") or ""))
                if m:
                    v["culprits"][m.group(1).rstrip(".,;:")] += ex
            else:
                v["zero_write"] += zw
                v["read"] += rd
                v["written"] += wr
                # Per-hour write history, ORDERED, for "stopped writing" vs
                # "never wrote" vs "started writing".
                if h:
                    hb = v["hours"].setdefault(h, {"wrote": False, "read": False})
                    hb["wrote"] = hb["wrote"] or wr > 0
                    hb["read"] = hb["read"] or rd > 0
                mem = num(r.get("median_peak_memory_usage"))
                if h and mem is not None:
                    v["mem"].append((h, mem, wr))

        # ---- attribution: group failing views by the view their message names.
        # Under the default setting every sibling carries the culprit's message;
        # under ignore_errors only the culprit has rows. Either way the culprit
        # is the named view, and its own row count is the number of failed
        # INSERTs — the siblings are the same failures seen again.
        groups = {}      # culprit -> {"failures", "codes", "siblings"}
        unattributed = []
        for k, v in views.items():
            if not v["failures"]:
                continue
            if v["culprits"]:
                for c, n in v["culprits"].items():
                    g = groups.setdefault(c, {"failures": 0, "codes": Counter(), "self_codes": None, "siblings": set(), "self": False})
                    if c == k:
                        # The culprit's own rows are the authoritative count and
                        # codes; siblings only repeat them.
                        g["failures"] = max(g["failures"], v["failures"])
                        g["self_codes"] = Counter(v["codes"])
                        g["self"] = True
                    else:
                        g["siblings"].add(k)
                        if not g["self"]:
                            g["failures"] = max(g["failures"], n)
                            g["codes"].update(v["codes"])
            else:
                unattributed.append((k, v))
        # Per-hour failed INSERTs for the timeline: the max over views in that
        # hour (siblings repeat the culprit's count), never the sum.
        for h in set(hh for v in views.values() for hh in v["fail_hours"]):
            tl(h)["mv_failed"] = max(v["fail_hours"].get(h, 0) for v in views.values())

        total_exec = sum(v["executions"] for v in views.values())
        out["query_views_log"] = {
            "views": len(views), "executions": total_exec,
            "written_rows": sum(v["written"] for v in views.values()),
            "views_failing": len(groups) + len(unattributed),
            "views_never_wrote": sum(1 for v in views.values()
                                     if v["written"] == 0 and v["read"] > 0),
        }

        # ---- top views by executions (usage, not a finding). `failures` is the
        # view's own ExceptionWhileProcessing count; for a sibling that is the
        # culprit's failures seen again, which the findings below explain.
        out["top_views"] = [{
            "view": k, "executions": v["executions"], "written_rows": v["written"],
            "zero_write_pct": (v["zero_write"] * 100 // v["executions"]) if v["executions"] else 0,
            "failures": v["failures"],
            "median_peak_mem": human(sorted(m[1] for m in v["mem"])[len(v["mem"]) // 2]) if v["mem"] else "",
            "max_ms": v["max_ms"],
        } for k, v in sorted(views.items(), key=lambda kv: -kv[1]["executions"])[:10]]

        # ---- HC-7.7 one finding per culprit
        for c, g in sorted(groups.items(), key=lambda kv: -kv[1]["failures"])[:3]:
            code_src = g["self_codes"] if g["self_codes"] is not None else g["codes"]
            codes = ", ".join(f"{ERROR_NAMES.get(x, x)}({x})={n}" for x, n in code_src.most_common(3))
            sev = "critical" if g["failures"] >= 100 else "warning"
            if g["siblings"]:
                mode = (f"{len(g['siblings'])} sibling view(s) carry its message — the INSERTs failed "
                        "(default setting), so every view in the pipeline was marked")
            else:
                mode = ("no sibling carries its message — consistent with materialized_views_ignore_errors = 1, "
                        "where the INSERT succeeds and only the throwing view is recorded (text_log: "
                        "'Error is ignored because the setting materialized_views_ignore_errors is enabled')")
            add(sev, "inserts",
                f"materialized view `{c}` failed {g['failures']} push(es) — the base part committed and the "
                "target did not",
                f"{codes}; named in the exception text; {mode}", "HC-7.7/P-36")
        if unattributed:
            total = sum(v["failures"] for _, v in unattributed)
            all_codes = Counter()
            for _, v in unattributed:
                all_codes.update(v["codes"])
            codes = ", ".join(f"{ERROR_NAMES.get(x, x)}({x})={n}" for x, n in all_codes.most_common(3))
            if len(unattributed) == 1:
                k, v = unattributed[0]
                add("critical" if v["failures"] >= 100 else "warning", "inserts",
                    f"materialized view `{k}` failed {v['failures']} push(es) — the base part committed and the "
                    "target did not", f"{codes}; the only failing view (no exception text to confirm)", "HC-7.7/P-36")
            else:
                add("critical" if max(v["failures"] for _, v in unattributed) >= 100 else "warning", "inserts",
                    f"{len(unattributed)} materialized view(s) carry failed pushes, up to {max(v['failures'] for _, v in unattributed)} each "
                    "— the base parts committed and the targets did not; attribution unavailable (no exception "
                    "text names the view — gov, or a message without 'while pushing to view')",
                    f"{codes}; views: " + ", ".join(k for k, _ in unattributed[:5]), "HC-7.7/P-36")

        # ---- HC-7.8 a view that STOPPED writing, vs one that never wrote.
        # Ordered: the last hour that wrote, then the run of LATER hours that read
        # rows and wrote none. The final bucket of the window is still filling
        # and is left out. The run must be longer than the view's own largest
        # earlier gap between writes — a view that writes every six hours has a
        # five-hour gap by design, and three quiet hours at the end are not news.
        stopped = []
        for k, v in views.items():
            hours = sorted(v["hours"].items())
            wrote_hours = [h for h, b in hours if b["wrote"]]
            if not wrote_hours:
                continue
            last_write = wrote_hours[-1]
            trailing = [h for h, b in hours
                        if h > last_write and h != last_hour_global and b["read"] and not b["wrote"]]
            max_gap = 0
            for a, b in zip(wrote_hours, wrote_hours[1:]):
                gap = sum(1 for h, hb in hours if a < h < b and hb["read"] and not hb["wrote"])
                max_gap = max(max_gap, gap)
            if len(trailing) >= 2 and len(trailing) > max_gap:
                stopped.append((k, last_write, trailing, len(wrote_hours), max_gap))
        for k, last_write, trailing, nwrote, max_gap in sorted(stopped, key=lambda x: -len(x[2]))[:3]:
            add("warning", "inserts",
                f"materialized view `{k}` stopped writing: wrote until {last_write}, then {len(trailing)} hour(s) "
                f"through {trailing[-1]} read rows and wrote none",
                f"not a filtering MV — it wrote in {nwrote} hour(s) of the same window and its longest earlier "
                f"quiet gap was {max_gap} hour(s); check as_select and any table it JOINs",
                "HC-7.8/P-35")
        never = [k for k, v in views.items() if v["written"] == 0 and v["read"] > 0]
        if never:
            add("info", "inserts",
                f"{len(never)} materialized view(s) read rows but never wrote one in the window",
                "expected for a filtering MV — verify against system.tables.as_select before treating as a fault",
                "HC-7.8/P-35")

        # ---- HC-5.9 per-view memory step change: the hourly buckets split in
        # half by count, first half against second.
        for k, v in views.items():
            if len(v["mem"]) < 6:
                continue
            ms = sorted(v["mem"])
            half = len(ms) // 2
            a = [m[1] for m in ms[:half]]
            b = [m[1] for m in ms[half:]]
            wa = sum(m[2] for m in ms[:half])
            wb = sum(m[2] for m in ms[half:])
            med_a = sorted(a)[len(a) // 2]
            med_b = sorted(b)[len(b) // 2]
            if med_a > 0 and med_b >= 3 * med_a and wa > 0 and 0.8 <= wb / wa <= 1.25:
                add("warning", "memory",
                    f"materialized view `{k}` median peak memory rose {round(med_b / med_a, 1)}x "
                    f"({human(med_a)} → {human(med_b)}) while written rows stayed flat",
                    f"first half {ms[0][0]} → second half {ms[-1][0]}; check system.version for an upgrade",
                    "HC-5.9/P-54")

    # ---- incident hours: elevated exceptions, stalled merges, Keeper loss, failing background ops
    exc_hours = [t["exceptions"] for t in timeline.values() if t["exceptions"]]
    med = sorted(exc_hours)[len(exc_hours) // 2] if exc_hours else 0
    incident = []
    for h in sorted(timeline):
        t = timeline[h]
        flags = []
        if t["exceptions"] >= 50 and (t["exceptions"] >= 0.2 * max(t["queries"], 1) or t["exceptions"] >= 5 * max(med, 1)):
            flags.append("exceptions")
        if not pl_12h and t["new_parts"] > 100 and t["merges"] == 0:
            flags.append("no merges")
        if t.get("keeper"):
            flags.append(f"keeper {t['keeper']}")
        if sum(t["failed_bg"].values()) > 50:
            flags.append("bg failures")
        # Threshold like every other flag: one failed push an hour for three days
        # is a finding (HC-7.7 reports it), not 72 incident hours that push a
        # real TOO_MANY_PARTS hour out of the 48-row table.
        if t.get("mv_failed", 0) >= 10:
            flags.append(f"mv failures {t['mv_failed']}")
        if flags:
            incident.append({"hour": h, "queries": t["queries"], "exceptions": t["exceptions"],
                             "top_codes": ", ".join(f"{ERROR_NAMES.get(c, c)}={n}" for c, n in t["codes"].most_common(3)),
                             "new_parts": t["new_parts"], "merges": t["merges"], "failed_bg": sum(t["failed_bg"].values()),
                             "zk_hw": t["zk_hw"], "tx_pct": t.get("tx_pct"), "flags": ", ".join(flags)})
    out["incident_hours"] = incident[:48]
    if incident:
        out["notes"].append(f"incident hours detected: {incident[0]['hour']} → {incident[-1]['hour']} ({len(incident)} hour(s)) — see the timeline table")

    # ---- snapshots added for Keeper / object-storage incidents
    am = read_jsonl(first("system.asynchronous_metrics_*.jsonl", base))
    uptime = None
    if am:
        ups = [num(r.get("value")) for r in am if r.get("metric") == "Uptime"]
        ups = [u for u in ups if u is not None]
        if ups:
            uptime = min(ups)
            out["uptime_seconds"] = uptime
    mt = read_jsonl(first("system.metrics_*.jsonl", base))
    if mt:
        by_host = {}
        for r in mt:
            by_host.setdefault(r.get("hostname", ""), {})[r.get("metric")] = num(r.get("value"))
        for host, mm in by_host.items():
            who = f" on {host}" if host else ""
            # ZooKeeperSession is exported by every build and sits at 0 on any
            # server with no Keeper configured, so the metric alone cannot tell
            # "the session was lost" from "there was never a session". Always
            # report it, but only call it critical when something independent
            # shows Keeper is in use: a Replicated*/Shared* table (system.replicas
            # has rows) or Keeper traffic during the window.
            if mm.get("ZooKeeperSession") == 0:
                keeper_in_use = bool(reps) or bool(tx_vals and max(tx_vals) > 0)
                add("critical" if keeper_in_use else "info", "keeper",
                    f"no Keeper session right now (ZooKeeperSession = 0){who}"
                    + ("" if keeper_in_use else " — expected on a single-node installation without Keeper;"
                                                " no replicated tables and no Keeper traffic in the window"),
                    "system.metrics", "HC-3.12")
            if (mm.get("ReadonlyReplica") or 0) > 0:
                add("critical", "replication", f"{mm['ReadonlyReplica']} read-only replica table(s) right now{who}", "system.metrics", "HC-1.4")
        cache = {h: mm.get("MetadataFromKeeperCacheObjects") for h, mm in by_host.items() if mm.get("MetadataFromKeeperCacheObjects") is not None}
        if len(cache) >= 2:
            vals = sorted(cache.values())
            median = vals[len(vals) // 2]
            low = [h for h, v in cache.items() if median > 1000 and v < median / 100]
            if low:
                add("warning", "storage", f"{len(low)} replica(s) with an almost empty Keeper metadata cache (MetadataFromKeeperCacheObjects ≪ peers, median {int(median)})",
                    ", ".join(low[:6]), "HC-3.12/P-58")
    zc = read_jsonl(first("system.zookeeper_connection_*.jsonl", base))
    for r in zc:
        who = f" on {r['hostname']}" if r.get("hostname") else ""
        if num(r.get("is_expired")):
            add("critical", "keeper", f"Keeper session expired right now{who}", f"host {r.get('host')}", "HC-3.9")
        age = num(r.get("session_uptime_elapsed_seconds"))
        if age is not None and uptime and age < uptime / 10 and uptime > 3600:
            add("warning", "keeper", f"Keeper session is {int(age // 60)} min old on a server up {int(uptime // 3600)} h{who} — the session was re-established at {r.get('connected_time')}",
                f"host {r.get('host')}", "HC-3.9/P-57")
    dbs = read_jsonl(first("system.databases_*.jsonl", base))
    if dbs:
        eng = Counter(r.get("engine") for r in dbs)
        out["databases"] = dict(eng)
        if eng.get("Replicated", 0) >= 50:
            add("info", "keeper", f"{eng['Replicated']} Replicated databases (of {len(dbs)}) — one DDLWorker and Keeper watch set each, per replica",
                "system.databases", "HC-3.13")
    ddl = read_jsonl(first("system.distributed_ddl_queue_*.jsonl", base))
    if ddl:
        ref = run_ts or datetime.now()
        stuck = [r for r in ddl if r.get("status") not in ("Finished", None) and parse_dt(r.get("query_create_time")) and (ref - parse_dt(r.get("query_create_time"))).total_seconds() > 600]
        if stuck:
            hosts = Counter(r.get("host") for r in stuck)
            add("warning", "ddl", f"{len(stuck)} DDL queue row(s) not Finished after 10 min", "hosts: " + ", ".join(f"{h}×{n}" for h, n in hosts.most_common(4)), "HC-3.11")
        codes = Counter(num(r.get("exception_code")) for r in ddl if num(r.get("exception_code")))
        if codes:
            add("info", "ddl", "DDL queue exceptions", ", ".join(f"{ERROR_NAMES.get(c, c)}={n}" for c, n in codes.most_common(5)), "HC-3.11")
    bsl = read_jsonl(first("system.blob_storage_log_7_days_*.jsonl", base))
    if bsl:
        failed = sum(num(r.get("count")) or 0 for r in bsl if num(r.get("failed")))
        if failed:
            ex = next((r.get("example_error") for r in bsl if num(r.get("failed")) and r.get("example_error")), "")
            add("warning", "storage", f"{failed} failed object-storage operation(s) in blob_storage_log", str(ex)[:200], "HC-4.9/P-58")
    # ---- Keeper's own view: availability, a member behind the retained log,
    # the snapshot transfer (HC-3.18-3.20, P-61). Only from what the members
    # answered — a value Keeper did not report is never assumed — and
    # cross-member comparisons only within one ensemble: the files hold the
    # default ensemble and every auxiliary ZooKeeper, and a bundle without the
    # "# ensemble:" line cannot tell them apart.
    kms = read_keeper_members(base)
    if kms:
        groups = {}
        for k in kms:
            # unknown ensemble: each member on its own
            groups.setdefault(k["ensemble"] or ("?", k["member"]), []).append(k)
        for key, grp in groups.items():
            known = not isinstance(key, tuple)
            label = f"ensemble {key}" if known and key != "default" else "Keeper"
            serving = [k for k in grp if k["state"] == "serving"]
            self_down = [k for k in grp if k["state"] == "not serving"]
            probe = [k for k in grp if k["state"] == "probe failed"]
            if self_down or probe:
                # The files hold the members THIS server knows, not proven
                # voting membership, so a quorum loss is stated only when the
                # members themselves say so: two or more answering "not
                # serving" and none serving.
                if known and len(self_down) >= 2 and not serving:
                    add("critical", "keeper",
                        f"{label}: no member in this bundle is serving — {len(self_down)} answered '… not currently serving requests' (Keeper's or ZooKeeper's own reply): no leader, writes through it fail unless members outside the bundle hold a quorum: "
                        + ", ".join(k["member"] for k in self_down),
                        "keeper/<member>.txt srvr/mntr replies", "HC-3.18/P-57")
                else:
                    add("warning", "keeper",
                        f"{label}: " + ", ".join(f"{k['member']} {k['state']}" for k in self_down + probe)
                        + f" ({len(serving)} serving in this bundle) — quorum is not judged from these files: they hold the members this server knows, and a probe the collector could not finish says nothing about the voters' own links",
                        "keeper/<member>.txt — 'not serving' is Keeper's answer, 'probe failed' the collector's timeout or refusal", "HC-3.18/P-57")
            if known:
                # Only the leader's own first_log_idx says what it retains:
                # followers compact independently, so without an observed
                # leader no member can be declared behind it.
                # Exactly one: mid-election two members can report leader,
                # and then neither says what "the leader" retains.
                leaders = [k for k in grp if k["role"] == "leader" and k["state"] == "serving"]
                leader = leaders[0] if len(leaders) == 1 else None
                ref = leader["kv"].get(("lgif", "first_log_idx")) if leader else None
                if isinstance(ref, (int, float)):
                    for k in grp:
                        last = k["kv"].get(("lgif", "last_log_idx"))
                        if k is leader or not isinstance(last, (int, float)) or last >= ref:
                            continue
                        snap = max((x["kv"].get(("mntr", "zk_latest_snapshot_size")) or 0 for x in grp), default=0)
                        add("critical", "keeper",
                            f"{label}: member {k['member']} is behind the leader's retained log (its last_log_idx {int(last)} < first_log_idx {int(ref)}, {int(ref - last)} entries) — it can rejoin only through a full snapshot"
                            + (f" ({human(snap)})" if snap else "") + "; keep it stopped until snapshot_transfer_chunk_size is set on the serving members",
                            "keeper/<member>.txt lgif", "HC-3.19/P-61")
            # The leader sends the snapshot, and any member can be leader:
            # the largest snapshot in the ensemble against each member's own
            # chunk setting — never across ensembles.
            snap = max((k["kv"].get(("mntr", "zk_latest_snapshot_size")) or 0 for k in grp), default=0)
            chunk0 = [k["member"] for k in grp if k["kv"].get(("conf", "snapshot_transfer_chunk_size")) == 0]
            if chunk0 and snap > 2**30:
                add("critical" if snap > INT32_MAX else "warning", "keeper",
                    f"{label}: snapshot is {human(snap)} and snapshot_transfer_chunk_size = 0 on {', '.join(chunk0)}: it is sent to a lagging member as ONE object, and above 2 GiB its size wraps a 32-bit sum and the transfer fails (std::bad_alloc) — every leader in turn, leaving the ensemble leaderless"
                    + ("" if snap > INT32_MAX else " — not yet, but growing")
                    + ". Set snapshot_transfer_chunk_size (e.g. 100000000) and nuraft_snapshot_sync_ctx_timeout_ms (e.g. 900000) on every member before a member falls behind",
                    "keeper/<member>.txt mntr zk_latest_snapshot_size, conf snapshot_transfer_chunk_size", "HC-3.20/P-61")
        # Snapshot format, per member against ITS version: V7 widened seq_num
        # from int32 to int64; the default is 6 up to 26.7 and 8 from 26.8.
        fmt_groups = {}  # (severity, why, format) -> members: one finding per verdict
        for k in kms:
            v = k["kv"].get(("conf", "write_snapshot_version"))
            if not isinstance(v, (int, float)) or v >= 7:
                continue
            ver = k["version"]
            if ver and ver >= (26, 8):
                sev, why = "warning", f"pinned below the default of 8 on {ver[0]}.{ver[1]}"
            elif ver:
                sev, why = "info", f"the default on {ver[0]}.{ver[1]} (26.8 writes 8)"
            else:
                sev, why = "info", "Keeper version not reported, so whether it is the default is unknown"
            fmt_groups.setdefault((sev, why, int(v)), []).append(k["member"])
        for (sev, why, v), names in fmt_groups.items():
            add(sev, "keeper",
                f"Keeper {'member' if len(names) == 1 else 'members'} {', '.join(names)} {'writes' if len(names) == 1 else 'write'} snapshot format {v} (write_snapshot_version < 7): sequential-node counters are 32-bit in it, and a counter past 2^31 stops snapshot writing ('overflows int32, upgrade to snapshot version >= V7') — {why}; raise it only once every member runs a version that reads the new format",
                "keeper/<member>.txt conf write_snapshot_version, srvr version", "HC-3.20")
        out["keeper_members"] = [{"member": k["member"], "ensemble": k["ensemble"], "state": k["state"], "role": k["role"]} for k in kms]
    zl = read_jsonl(first("system.zookeeper_log_errors_1_day_*.jsonl", base))
    if zl:
        errs = Counter()
        loss_hours = set()
        for r in zl:
            e = r.get("error")
            n_failed = num(r.get("failed_requests")) or 0
            errs[e] += n_failed
            h = hour_key(r.get("time"))
            if h and e in ("ZSESSIONEXPIRED", "ZCONNECTIONLOSS", "ZOPERATIONTIMEOUT"):
                loss_hours.add(h)
        bad = {e: n for e, n in errs.items() if e in ("ZSESSIONEXPIRED", "ZCONNECTIONLOSS", "ZOPERATIONTIMEOUT")}
        if bad:
            add("warning", "keeper", "zookeeper_log: failed Keeper requests with loss errors — " + ", ".join(f"{e}={n}" for e, n in bad.items()),
                "hours: " + ", ".join(sorted(loss_hours)[:8]), "HC-3.10")
    aggregated_zk_checks(base, add)
    lag_and_schedule_pool_checks(base, add)
    distribution_queue_checks(base, add)
    memory_checks(base, add)
    cloud_patterns_checks(base, add)
    backup_checks(base, add)
    config_merge_checks(base, add)
    th = read_jsonl(first("system.text_log_histogram_1_day_*.jsonl", base))
    if th:
        per_hour = Counter()
        cls = Counter()
        for r in th:
            if r.get("level") in ("Error", "Fatal", "Critical"):
                h = hour_key(r.get("time"))
                per_hour[h] += num(r.get("count")) or 0
                cls[r.get("logger_class")] += num(r.get("count")) or 0
        if per_hour:
            peak_h, peak_n = per_hour.most_common(1)[0]
            quiet = sorted(per_hour.values())[len(per_hour) // 2]
            out["text_log_histogram"] = {"error_hours": len(per_hour), "peak_hour": peak_h, "peak_errors": peak_n, "median_errors": quiet,
                                         "top_classes": [f"{c}={n}" for c, n in cls.most_common(6)]}
            if quiet and peak_n >= 10 * quiet:
                add("warning", "logs", f"Error-level log volume peaked at {peak_n} lines in hour {peak_h} (median hour {quiet})",
                    "top classes: " + ", ".join(f"{c}={n}" for c, n in cls.most_common(4)), "HC-11.5")

    # ---- execution_log.txt: which collectors ran, failed, and what they cost
    xl_path = os.path.join(base, "execution_log.txt")
    if os.path.exists(xl_path):
        rows = []
        # The header answers "which node is this, and was it just restarted" —
        # the two questions a fetch-lag escalation had to settle by hand from
        # thread ids and uptime, twice. key:   value lines until the Summary.
        run = {}
        with open(xl_path, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                if line.startswith("Summary"):
                    break
                m = re.match(r"^([a-z][a-z-]*):\s+(.*\S)\s*$", line)
                if m and m.group(1) not in ("started", "finished"):
                    run[m.group(1)] = m.group(2)
        if run:
            out["run"] = run
            fanned = out["mode"] == "cloud"
            if run.get("node"):
                if fanned:
                    out["notes"].append(f"identity probe answered by node {run['node']} (collected via {run.get('target', '?')}); the per-replica system tables "
                                        "(query_log, part_log, errors, metric_log, text_log …) fan out over every replica, the shared tables (parts, tables, columns, "
                                        "databases, replicas, replication_queue, mutations, detached_parts) are read from one replica — host facts, configuration and "
                                        "log files, when present, are the collector machine's: this node's only when the header has no mixed-host warning")
                else:
                    out["notes"].append(f"this bundle describes node {run['node']} (collected via {run.get('target', '?')})")
            up = re.match(r"^(\d+)\s*s\b", run.get("uptime-seconds", ""))
            if up and int(up.group(1)) < 24 * 3600:
                who = f"the replica that answered the identity probe ({run.get('node', '?')}) restarted" if fanned else "server restarted"
                scope = ("its own parts, pools and Keeper session are post-restart; the other replicas' rows in the fanned-out tables are not affected"
                         if fanned else "parts, replicas, metrics, zookeeper_connection and the pools describe the post-restart node; part_log / metric_log / text_log before the restart are still in the window")
                add("info", "coverage", f"{who} {run.get('uptime', up.group(1) + ' s')} before collection — {scope}",
                    "a restart clears a parts-propagation backlog only temporarily; a node captured after one looks healthier than the cluster is", "HC-0")
            # How much was collected. An essential collection (a struggling
            # server, or -collect essential) has 1-day windows and skipped the
            # per-table collectors: their files are absent by design, and the
            # reason it was essential is itself a finding about the server.
            collect = run.get("collect", "")
            if collect.startswith("essential") or "switched to essential" in collect:
                add("warning", "coverage", f"essential collection — {collect}",
                    "execution_log.txt header `collect:`; skipped collectors are listed with status skipped — their absent files say nothing about health, "
                    "and windows are 1 day; ask for a `-collect full` run once the node is healthy for parts, tables, detached parts and the 3–7-day history", "HC-0")
            elif collect:
                out["notes"].append(f"collection: {collect}")
            if run.get("warnings"):
                # The collector prefixes each line: "Warning:" for something
                # that undermines the bundle, "Note:" for something expected
                # that the reader still has to know. A load-balanced endpoint
                # is a warning on a self-managed cluster and a note on a cloud
                # service, where it is the only way to connect and the
                # collection is built for it — so the prefix decides the
                # severity here rather than the mere presence of the line.
                for line in [w.strip() for w in str(run["warnings"]).split("|")]:
                    if not line:
                        continue
                    if line.startswith("Note:"):
                        add("info", "coverage", f"the collector noted at run time: {line}", "execution_log.txt header", "HC-0")
                    else:
                        add("warning", "coverage", f"the collector warned at run time: {line}", "execution_log.txt header", "HC-0")
        with open(xl_path, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                if not line.startswith("| ") or line.startswith("| # |") or line.startswith("|---"):
                    continue
                cells = [c.strip() for c in line.strip().strip("|").split("|")]
                if len(cells) < 10:
                    continue
                rows.append({"stage": cells[1], "name": cells[2], "source": cells[3], "status": cells[4],
                             "ms": num(cells[5]) or 0, "bytes": num(cells[6]) or 0, "rows": cells[7], "note": cells[8], "error": cells[9]})
        coll = [r for r in rows if r["stage"] == "collector"]
        if coll:
            ok = [r for r in coll if r["status"] == "ok"]
            failed = [r for r in coll if r["status"] == "failed"]
            slow = sorted(coll, key=lambda r: -r["ms"])[:3]
            out["execution_log"] = {"collectors": len(coll), "ok": len(ok), "failed": [f"{r['name']} ({r['source']}): {r['error'][:90]}" for r in failed],
                                    "slowest": [f"{r['name']} {r['ms'] / 1000:.1f} s" for r in slow], "total_s": round(sum(r["ms"] for r in coll) / 1000, 1)}
            last_hour = [r for r in ok if "last hour only" in r["note"]]
            if last_hour:
                add("warning", "coverage", f"{len(last_hour)} collector(s) cover only the last hour — their default window failed on memory or time and they were run again over 1 h",
                    "; ".join(f"{r['name']}: {r['note'].split('last hour only', 1)[1][:110].lstrip(' —')}" for r in last_hour)
                    + " — earlier log lines are not in the bundle; ask for them, or read logs/ when collected", "HC-0")
            timeouts = [r for r in failed if "Code: 159" in r["error"] or "TIMEOUT_EXCEEDED" in r["error"]]
            if timeouts:
                add("warning", "coverage", f"{len(timeouts)} collector(s) hit the tool's own -query-timeout (code 159) — the server was too slow for these system tables; their files are missing",
                    ", ".join(r["name"] for r in timeouts), "HC-0")
            grants = [r for r in failed if "Code: 497" in r["error"] or "ACCESS_DENIED" in r["error"]]
            if grants:
                add("warning", "coverage", f"{len(grants)} collector(s) failed on grants (497) — the bundle is narrowed to what the collector's user may read",
                    ", ".join(r["name"] for r in grants), "HC-0")
            # backup_log is created by the server's first backup; before it,
            # merge(system, '^backup_log') finds no table (code 36).
            no_backup_log = [r for r in failed if r["name"].startswith("system.backup_log") and "Code: 36" in r["error"]
                             and "table function merge" in r["error"] and "regular expression" in r["error"]]
            if no_backup_log:
                add("info", "backups", "no backup_log yet — no BACKUP or RESTORE has run since the table was enabled (or backup_log is disabled in the server config)",
                    "execution_log.txt: " + no_backup_log[0]["name"] + " — merge() found no backup_log table; nothing to judge, not a broken collector", "HC-12")
            # v0.12+: the collector looks at system.tables first and skips
            # the backup collectors that have nothing to read.
            for r in coll:
                if r["status"] != "skipped" or not r["name"].startswith(("system.backup_log", "system.backups")):
                    continue
                if r["note"].startswith("no backup recorded"):
                    if r["name"].startswith("system.backup_log"):
                        add("info", "backups", "no backup recorded on this server — system.backup_log is absent or empty, so the backup collectors were skipped",
                            f"execution_log.txt: {r['name']} skipped — {r['note'][:140]}", "HC-12")
                elif "have no system.backup_log" in r["note"]:
                    add("warning", "backups", "backup history not collected — some replicas have no system.backup_log, and the read across replicas would fail there",
                        f"execution_log.txt: {r['name']} skipped — {r['note'][:160]}; ask for system.backup_log from the replicas that have it", "HC-12")
            absent = [r for r in failed if r not in timeouts and r not in grants and r not in no_backup_log
                      and ("Code: 60" in r["error"] or "UNKNOWN_TABLE" in r["error"] or "Code: 139" in r["error"] or "NO_ELEMENTS_IN_CONFIG" in r["error"] or "Code: 81" in r["error"])]
            if absent:
                add("info", "coverage", f"{len(absent)} collector(s) did not run because the table or config is not present on this server — their files are absent, not empty",
                    "; ".join(f"{r['name']}: {r['error'][:70]}" for r in absent[:6]), "HC-0")
            other = [r for r in failed if r not in timeouts and r not in grants and r not in absent and r not in no_backup_log]
            if other:
                add("warning", "coverage", f"{len(other)} collector(s) failed for another reason (syntax, unknown column, network, write error) — evidence is missing, not absent",
                    "; ".join(f"{r['name']}: {r['error'][:90]}" for r in other[:6]), "HC-0")
            heavy = [r for r in coll if r["ms"] >= 60000]
            if heavy:
                add("info", "coverage", f"{len(heavy)} collector(s) took over a minute — candidates for a shorter window on this server",
                    ", ".join(f"{r['name']} {r['ms'] / 1000:.0f} s" for r in heavy), "HC-0")

    # ---- one node of a SharedMergeTree cluster? (is_smt computed above)
    if is_smt and out["mode"] == "onprem":
        cl = read_jsonl(first("system.clusters_*.jsonl", base))
        n = len({(r.get("host_name"), r.get("port")) for r in cl if r.get("cluster") == "default"}) or "N"
        out["notes"].append(f"SharedMergeTree cluster collected in onprem mode: this bundle describes ONE replica of {n} (parts, errors, part_log, query_log, text_log are per replica) — propose -mode cloud for the cluster view")

    # ---- dictionaries
    dicts = read_jsonl(first("system.dictionaries_*.jsonl", base))
    bad = [d for d in dicts if str(d.get("status", "")).startswith("FAILED") or d.get("last_exception")]
    if bad:
        add("warning", "dictionaries", f"{len(bad)} dictionary(ies) failed to load",
            "; ".join(f"{d.get('database')}.{d.get('name')} {d.get('status')}" for d in bad[:5]), "HC-9.1")

    # ---- metric_log memory / pools
    # Pool sizes first (used by the cluster-wide check below AND the per-host
    # file after it): system.server_settings from 23.3; system.settings only
    # BELOW 23.3 — on newer servers it still lists background_*_pool_size with
    # the old session defaults (8 / 128), not the server's real sizes, so a
    # bundle without the server_settings file gets no sizes rather than wrong
    # ones.
    sizes = {}
    vm = re.match(r"^(\d+)\.(\d+)", str(out.get("version") or ""))
    pre_233 = bool(vm) and (int(vm.group(1)), int(vm.group(2))) < (23, 3)
    size_files = ["system.server_settings_*.jsonl"] + (["system.settings_*.jsonl"] if pre_233 else [])
    for f in size_files:
        for r in read_jsonl(first(f, base)) or []:
            n = r.get("name")
            if n in ("background_fetches_pool_size", "background_schedule_pool_size", "background_pool_size",
                     "background_common_pool_size") and n not in sizes:
                sizes[n] = num(r.get("value"))
    pools = {}
    ml = read_jsonl(first("system.metric_log_7_days_*.jsonl", base))
    if ml:
        mem = [num(r.get("avg_memory_tracking_bytes")) or 0 for r in ml]
        pool = [num(r.get("max_merge_pool_tasks")) or 0 for r in ml]
        zk = sum(num(r.get("zk_hw_exceptions")) or 0 for r in ml)
        out["metric_log"] = {"hours": len(ml), "max_avg_memory_tracking": human(max(mem)), "max_merge_pool_tasks": max(pool),
                             "hours_pool_at_max": sum(1 for p in pool if p == max(pool)) if max(pool) else 0, "zk_hw_exceptions_total": zk}

        # ---- background pool saturation (HC-2.13 / HC-2.14). Sizes come from
        # system.server_settings (23.3+) or system.settings (older); the metric
        # is the hourly avg of tasks in the pool. Per hour, not per window:
        # 3 saturated hours in the last 24 is the finding.
        # "Last 24 h" is anchored on collection time (the run's start, from the
        # folder name), like the live alert's now() - 24 h — not on the newest
        # sample, which a metric_log that stopped updating days ago would put
        # in the past and turn stale buckets into a current finding.
        last_hour = max((r.get("time") or "" for r in ml), default="")
        anchor = run_ts or (parse_dt(last_hour) if last_hour else None)
        recent = [r for r in ml if r.get("time") and parse_dt(r["time"]) and anchor and
                  0 <= (anchor - parse_dt(r["time"])).total_seconds() <= 25 * 3600] if anchor else []
        if ml and anchor and not recent and last_hour and parse_dt(last_hour):
            gap_h = (anchor - parse_dt(last_hour)).total_seconds() / 3600
            out["notes"].append(f"metric_log_7_days ends {gap_h:.0f} h before collection — the background-pool check (HC-2.7/2.13/2.14) has no recent hour to judge and is skipped")
        # Each pool fails differently, so each gets its own consequence and pattern.
        IMPACT = {
            "fetch": ("a fetch that finds no free slot is dropped and re-selected next round, silently — on SharedMergeTree that is parts-propagation lag; "
                      "raise background_fetches_pool_size (IncreaseOnly: a config reload applies it live, no restart; never assume 16 — read the live size), "
                      "or reduce inserts/parts/tables", "P-59"),
            "schedule": ("periodic tasks are not lost but late — parts-set updates, fetch scheduling rounds, leader elections and cleanup wait for a slot, so new parts "
                         "are processed behind schedule (a pinned schedule pool leaves the fetch pool idle); raise background_schedule_pool_size (IncreaseOnly: a config "
                         "reload applies it live — only the per-type task cap waits for the next restart, so plan a rolling restart after the catch-up), raise "
                         "shared_merge_tree_leader_update_period_seconds, or drop empty tables", "P-59"),
            "merge": ("merges wait and parts accumulate — the too-many-parts build-up; raise background_pool_size (applies on config reload) or slow the "
                      "insert rate / batch inserts", "P-01"),
        }
        for label, col, setting, pct, hc in (("fetch", "avg_fetch_pool_tasks", "background_fetches_pool_size", 0.9, "HC-2.13"),
                                             ("schedule", "avg_schedule_pool_tasks", "background_schedule_pool_size", 0.95, "HC-2.14"),
                                             ("merge", "avg_merge_pool_tasks", "background_pool_size", 0.9, "HC-2.7")):
            # Cloud files carry the max over replicas of the per-replica hourly
            # average (v0.7+): one node at 16/16 among idle siblings must not
            # be averaged below the threshold.
            rcol = "max_replica_" + col
            vals = [num(r.get(rcol) if r.get(rcol) is not None else r.get(col)) for r in recent if r.get(rcol) is not None or r.get(col) is not None]
            if not vals:
                continue
            size = sizes.get(setting)
            info = {"max_avg": round(max(vals), 1), "size": size}
            if size:
                sat = sum(1 for v in vals if v >= pct * size)
                info["hours_saturated_24h"] = sat
                if sat >= 3:
                    # The bundle's settings file is read from ONE replica (the
                    # cloud collector does not fan settings out); the alerts
                    # compare each replica with its own size on the cluster.
                    scope = " (size from the replica that answered the settings query; the alert compares per replica)" if out["mode"] == "cloud" else ""
                    impact, pattern = IMPACT[label]
                    add("warning", "merges" if label == "merge" else "replication",
                        f"background {label} pool saturated: hourly average ≥ {int(pct * 100)}% of {setting} = {size}{scope} in {sat} of the last {len(vals)} hour(s) before collection (peak avg {info['max_avg']})",
                        impact, f"{hc}/{pattern}")
            pools[label] = info
        if pools:
            out["pools"] = pools
        if zk and not any(f["check"].startswith("HC-3.8") for f in findings):
            add("warning", "keeper", f"{zk} ZooKeeper/Keeper hardware exceptions over {len(ml)} hours", "metric_log.zk_hw_exceptions", "HC-3.5")

    # ---- per-host pools, live pool sizes, SharedMergeTree fetch counters,
    # leader elections and Keeper latency (system.metric_log_by_host_3_days,
    # cloud collections from v0.7). metric_log_7_days folds the replicas; this
    # file says WHICH host, at WHAT live size, and whether the fetch executor
    # is dropping work. The regex-selected columns may be absent on a version
    # without the counter — every read below tolerates a missing key.
    bh = read_jsonl(first("system.metric_log_by_host_3_days_*.jsonl", base))
    smt_fetch = {}
    bh_saturated = {}
    if bh:
        SIZE_COL = {"fetch": "max(CurrentMetric_BackgroundFetchesPoolSize)",
                    "schedule": "max(CurrentMetric_BackgroundSchedulePoolSize)",
                    "merge": "max(CurrentMetric_BackgroundMergesAndMutationsPoolSize)"}
        TASK_COL = {"fetch": "avg_fetch_pool_tasks", "schedule": "avg_schedule_pool_tasks", "merge": "avg_merge_pool_tasks"}
        SETTING = {"fetch": "background_fetches_pool_size", "schedule": "background_schedule_pool_size", "merge": "background_pool_size"}
        PCT = {"fetch": 0.9, "schedule": 0.95, "merge": 0.9}
        by_host = {}
        for r in bh:
            by_host.setdefault(r.get("hostname") or "?", []).append(r)
        for rows in by_host.values():
            rows.sort(key=lambda r: r.get("time") or "")
        hosts = sorted(by_host)
        last_bh = max((r.get("time") or "" for r in bh), default="")
        anchor_bh = run_ts or (parse_dt(last_bh) if last_bh else None)

        def recent_rows(rows):
            return [r for r in rows if r.get("time") and parse_dt(r["time"]) and anchor_bh
                    and 0 <= (anchor_bh - parse_dt(r["time"])).total_seconds() <= 25 * 3600]

        summary = {"hosts": len(hosts), "saturated": {}, "size_steps": []}
        for label in ("fetch", "schedule", "merge"):
            sat_hosts = {}
            for h, rows in by_host.items():
                rec = recent_rows(rows)
                hours, size_sat = 0, None
                for r in rec:
                    size = num(r.get(SIZE_COL[label])) or sizes.get(SETTING[label])
                    tasks = num(r.get(TASK_COL[label]))
                    if size and tasks is not None and tasks >= PCT[label] * size:
                        hours += 1
                        size_sat = size  # the size the pool was pinned AT (an increase later in the window must not hide it)
                if hours >= 3:
                    sat_hosts[h] = (hours, size_sat)
                # A step in the live size is a setting TRANSITION on that host.
                # metric_log spans restarts, so an increase is consistent with a
                # live reload or a restart with a new config; a decrease can
                # only be a restart (or a replaced host) — IncreaseOnly pools
                # cannot shrink live. The finding says which, never "reload".
                prev = None
                for r in rows:
                    sz = num(r.get(SIZE_COL[label]))
                    if sz is None:
                        continue
                    if prev is not None and sz != prev:
                        summary["size_steps"].append({"pool": label, "host": h, "hour": r.get("time"), "from": prev, "to": sz})
                    prev = sz
            if sat_hosts:
                summary["saturated"][label] = len(sat_hosts)
                bh_saturated[label] = sat_hosts
                shown = ", ".join(f"{h} {v[0]} h at size {v[1]}" for h, v in sorted(sat_hosts.items(), key=lambda kv: -kv[1][0])[:5])
                add("warning", "merges" if label == "merge" else "replication",
                    f"background {label} pool saturated on {len(sat_hosts)} of {len(hosts)} host(s): hourly average ≥ {int(PCT[label] * 100)}% of that host's live pool size in ≥ 3 of the last 24 h",
                    f"system.metric_log_by_host_3_days — {shown}" + (" …" if len(sat_hosts) > 5 else ""),
                    f"HC-2.15/{'P-01' if label == 'merge' else 'P-59'}")
        if summary["size_steps"]:
            by_change = Counter((st["pool"], st["from"], st["to"]) for st in summary["size_steps"])
            for (pool, a, b), n in by_change.most_common(3):
                first_hour = min(st["hour"] for st in summary["size_steps"] if (st["pool"], st["from"], st["to"]) == (pool, a, b))
                if (b or 0) > (a or 0):
                    how = ("an increase — consistent with a live config reload or a restart with a new config (metric_log spans restarts); "
                           "if the pool was pinned before it, the following hours are the catch-up, not the baseline")
                else:
                    how = ("a decrease — these pools are IncreaseOnly, so this can only be a restart with a smaller value or a replaced host; "
                           "read the hours around it as a restart, not a tuning step")
                add("info", "merges" if pool == "merge" else "replication",
                    f"{pool} pool size transition {a} → {b} on {n} host(s) (first at {first_hour}): {how}",
                    "system.metric_log_by_host_3_days max(CurrentMetric_Background*PoolSize)", "HC-2.15/P-59")
        # Fetch executor: parts selected for fetching vs fetches attempted.
        # The executor has no queue — a part that finds no free slot is
        # re-selected next round — so attempted ≪ selected is the drop.
        SEL = ("sum(ProfileEvent_SharedMergeTreeSelectPartsForRendezvousFetchParts)",
               "sum(ProfileEvent_SharedMergeTreeSelectPartsForCoordinatedFetchParts)")
        ATT = "sum(ProfileEvent_SharedMergeTreeDataPartsFetchAttempt)"
        ratios, att_per_h = {}, {}
        for h, rows in by_host.items():
            sel = sum((num(r.get(c)) or 0) for r in rows for c in SEL)
            # Absent column = the counter does not exist on this version
            # (regex-selected); present with 0 = parts were selected and
            # NOTHING was attempted — the strongest drop signal, ratio 0.
            att_present = any(ATT in r for r in rows)
            att = sum((num(r.get(ATT)) or 0) for r in rows)
            if sel > 0 and att_present:
                ratios[h] = att / sel
            rec = [v for v in ((num(r.get(ATT)) or 0) for r in recent_rows(rows)) if v > 0]
            if len(rec) >= 6:
                mean = sum(rec) / len(rec)
                att_per_h[h] = (round(mean), round(100 * (max(rec) - min(rec)) / mean) if mean else 0)
        if ratios:
            worst_h = min(ratios, key=ratios.get)
            smt_fetch = {"min_ratio": round(ratios[worst_h], 2), "host": worst_h,
                         "hosts_below_half": sum(1 for v in ratios.values() if v < 0.5)}
            if smt_fetch["hosts_below_half"]:
                add("warning", "replication",
                    f"fetch executor dropping work on {smt_fetch['hosts_below_half']} of {len(ratios)} host(s): fetches attempted / parts selected for fetching = {smt_fetch['min_ratio']} at worst ({worst_h}, 3 days)",
                    "system.metric_log_by_host_3_days sum(ProfileEvent_SharedMergeTreeDataPartsFetchAttempt) vs sum(ProfileEvent_SharedMergeTreeSelectPartsFor*FetchParts) — no queue: a part with no free slot is re-selected next round",
                    "HC-2.15/P-59")
        if att_per_h and "fetch" in bh_saturated:
            flat = [h for h, (mean, spread) in att_per_h.items() if spread <= 20 and h in bh_saturated["fetch"]]
            if flat:
                means = [att_per_h[h][0] for h in flat]
                rng = f"{min(means)}" if min(means) == max(means) else f"{min(means)}–{max(means)}"
                out["notes"].append(f"fetch throughput on {len(flat)} saturated host(s) is flat at ≈ {rng} fetch attempts/h (spread ≤ 20 % over the last 24 h) — a pool working at its ceiling, not a stall; the ceiling ≈ pool size × 3600 / seconds per fetch, so more slots raise it")
        # Leader elections: one schedule-pool task per table per period.
        ELE = ("sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesLeaderSuccessfulElection)",
               "sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesLeaderFailedElection)")
        el_rates = {}
        for h, rows in by_host.items():
            rec = recent_rows(rows)
            tot = sum((num(r.get(c)) or 0) for r in rec for c in ELE)
            if rec and tot:
                el_rates[h] = tot / (3600 * len(rec))
        if el_rates:
            peak_h = max(el_rates, key=el_rates.get)
            summary["elections_per_s_max"] = round(el_rates[peak_h], 1)
            if el_rates[peak_h] >= 100:
                add("info", "replication",
                    f"SharedMergeTree leader elections ≈ {round(el_rates[peak_h])}/s on {peak_h} (last 24 h) — each one is a schedule-pool task; the rate is Shared* tables / shared_merge_tree_leader_update_period_seconds (default 30 s, 300 validated at tens of thousands of tables)",
                    "system.metric_log_by_host_3_days sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesLeader*Election)", "HC-2.16/P-59")
        # Keeper latency per host against the fleet median.
        lat = {}
        for h, rows in by_host.items():
            tx = sum((num(r.get("zk_transactions")) or 0) for r in rows)
            wait = sum((num(r.get("zk_wait_us")) or 0) for r in rows)
            if tx > 0:
                lat[h] = wait / tx / 1000.0
        if len(lat) >= 3:
            med = sorted(lat.values())[len(lat) // 2]
            slow = {h: v for h, v in lat.items() if v > 2 * med and v > 5}
            if slow:
                add("warning", "keeper",
                    f"Keeper request latency on {len(slow)} host(s) is above 2× the fleet median ({med:.1f} ms/tx): "
                    + ", ".join(f"{h} {v:.0f} ms" for h, v in sorted(slow.items(), key=lambda kv: -kv[1])[:5]),
                    "system.metric_log_by_host_3_days zk_wait_us / zk_transactions — that replica's network or the Keeper member its session sits on (zookeeper_connection.host), not a Keeper-wide incident",
                    "HC-3.17")
        out["pools_by_host"] = summary

    # ---- empty and tiny Shared* tables (system.tables.total_rows, collected
    # since v0.6). Each one still runs its periodic schedule-pool tasks and a
    # leader election per period, so they are load without data.
    known = [r for r in shared_tables if num(r.get("total_rows")) is not None]
    if known:
        empty = sum(1 for r in known if num(r.get("total_rows")) == 0)
        tiny = sum(1 for r in known if 0 < num(r.get("total_rows")) < 100)
        out["shared_tables"] = {"total": len(shared_tables), "empty": empty, "under_100_rows": tiny}
        if len(known) >= 100 and (empty + tiny) / len(known) > 0.2:
            add("info", "schema",
                f"{empty} of {len(known)} Shared*MergeTree tables are empty and {tiny} more hold fewer than 100 rows ({round(100 * (empty + tiny) / len(known))}%) — each still runs its schedule-pool tasks and leader elections; dropping or consolidating them lowers the load that pins the schedule pool",
                "system.tables total_rows", "HC-2.16/P-59")

    # ---- server-wide MergeTree settings (system.merge_tree_settings, v0.7)
    mts = read_jsonl(first("system.merge_tree_settings_*.jsonl", base))
    if mts:
        out["merge_tree_settings_changed"] = [{"name": r.get("name"), "value": r.get("value")} for r in mts if num(r.get("changed")) == 1]
        if shared_tables:
            byname = {r.get("name"): r for r in mts}
            batch = byname.get("shared_merge_tree_parts_load_batch_size", {})
            period = byname.get("shared_merge_tree_leader_update_period_seconds", {})
            per = num(period.get("value"))
            out["smt_settings"] = {"parts_load_batch_size": batch.get("value"), "leader_update_period_seconds": period.get("value"),
                                   "estimated_elections_per_s": round(len(shared_tables) / per, 1) if per else None}
            if len(shared_tables) >= 5000 and per and num(batch.get("changed")) == 0 and num(period.get("changed")) == 0:
                add("info", "settings",
                    f"SharedMergeTree settings at their defaults with {len(shared_tables)} Shared* tables on this replica: shared_merge_tree_parts_load_batch_size = {batch.get('value')} (fetches one table schedules per round), shared_merge_tree_leader_update_period_seconds = {period.get('value')} (≈ {round(len(shared_tables) / per)} leader elections/s per replica)",
                    "system.merge_tree_settings — 64 and 300 were validated at this scale; both are MergeTree settings (server <merge_tree> block, or ALTER … MODIFY SETTING per table)", "HC-2.16/P-59")

    # ---- P-59 verdict: a pool at its size for hours AND parts visibly behind
    sat = sorted({l for l, i in pools.items() if (i.get("hours_saturated_24h") or 0) >= 3 and l != "merge"}
                 | {l for l in bh_saturated if l != "merge"})
    lag = out.get("smt_lag")
    if is_smt and sat and (lag or smt_fetch.get("hosts_below_half")):
        where = (f"{lag['rows']} table row(s) are behind on {lag['hosts']} host(s) (worst {lag['worst']})" if lag
                 else f"fetches attempted / parts selected = {smt_fetch['min_ratio']}")
        # Capacity: name the sizes this bundle shows, and quote the validated
        # step only as a reference point from the defaults.
        cur = {l: (pools.get(l) or {}).get("size") for l in ("fetch", "schedule")}
        cur_txt = ", ".join(f"{l} {cur[l]}" for l in ("fetch", "schedule") if cur.get(l))
        capacity = ("raise background_fetches_pool_size and background_schedule_pool_size (both IncreaseOnly — a config reload applies them live"
                    + (f"; current {cur_txt}" if cur_txt else "")
                    + "; from the defaults, 16 → 128 and 512 → 1024 cleared a backlog at tens of thousands of tables within the hour — size against fetch attempts/h and the table count, not to those numbers), "
                    "a few replicas at a time while watching object-store latency and Keeper ms/tx, then plan a rolling restart so the schedule pool's per-type cap adopts the new size")
        # Demand: the exact 32 → 64 / 30 → 300 transitions only apply while
        # both SMT settings are still at their defaults; otherwise report what
        # is set and leave the direction to capacity.
        ss = out.get("smt_settings") or {}
        b_val, p_val = ss.get("parts_load_batch_size"), ss.get("leader_update_period_seconds")
        if b_val is not None and p_val is not None and str(b_val) == "32" and str(p_val) == "30":
            demand = "raise shared_merge_tree_parts_load_batch_size 32 → 64 and shared_merge_tree_leader_update_period_seconds 30 → 300 (both at their defaults here)"
        elif b_val is not None or p_val is not None:
            demand = (f"shared_merge_tree_parts_load_batch_size = {b_val} and shared_merge_tree_leader_update_period_seconds = {p_val} are already set here — "
                      "revisit them against fetch attempts/h and elections/s (a larger batch fetches more per round, a longer period lowers schedule-pool load) rather than applying fixed values")
        else:
            demand = ("check shared_merge_tree_parts_load_batch_size and shared_merge_tree_leader_update_period_seconds first (defaults 32 and 30 s; 64 and 300 were validated at tens of thousands of tables; "
                      "system.merge_tree_settings is absent from this bundle)")
        add("warning", "replication",
            f"consistent with P-59 — SharedMergeTree parts-propagation lag from background pool saturation: the {' and '.join(sat)} pool(s) sat at their size for hours while {where}",
            f"remedy — capacity: {capacity}. Demand: {demand}; then fewer and larger inserts, and drop empty tables. Meanwhile select_sequential_consistency = 1 for reads that must be consistent — a restart only bulk-loads the parts once. "
            "Verify afterwards in the same files: the live pool size increased on every host, fetch attempts surge then settle, inserts_in_queue → 0 per host",
            "P-59")

    # ---- host info
    hi_path = os.path.join(base, "host_info.json")
    if os.path.exists(hi_path):
        with open(hi_path, encoding="utf-8") as fh:
            hi = json.load(fh)
        out["host"] = {"hostname": hi.get("os", {}).get("hostname"), "distro": f"{hi.get('os', {}).get('distro', '')} {hi.get('os', {}).get('distro_version', '')}".strip(),
                       "kernel": hi.get("os", {}).get("kernel_version"), "cpus": hi.get("cpu", {}).get("logical_cpus"),
                       "load": hi.get("cpu", {}).get("load_avg_1_5_15"), "ram": human(hi.get("memory", {}).get("total_bytes")),
                       "available": human(hi.get("memory", {}).get("available_bytes")), "notes": hi.get("notes")}
        t = hi.get("clickhouse_relevant_tunables", {}) or {}
        memi = hi.get("memory", {}) or {}
        if "always" in str(t.get("transparent_hugepages", "")):
            add("warning", "host", "transparent_hugepages = always (ClickHouse warns at startup)", "host_info.json", "HC-10.1")
        if str(t.get("vm_overcommit_memory", "")).strip() == "2":
            add("warning", "host", "vm.overcommit_memory = 2 (ClickHouse warns at startup)", "host_info.json", "HC-10.2")
        if memi.get("available") and (num(memi.get("available_bytes")) or 0) and num(memi.get("available_bytes")) < 2 * GIB:
            add("warning", "host", f"available memory {human(memi.get('available_bytes'))} < 2 GiB", "host_info.json", "HC-10.3")
        cg = num(t.get("cgroup_memory_limit_bytes"))
        tot = num(memi.get("total_bytes"))
        if cg and tot and cg < tot * 0.9:
            add("info", "host", f"cgroup memory limit {human(cg)} below host RAM {human(tot)} — the cgroup is the real ceiling", "host_info.json", "HC-10.4")
        nofile = num(t.get("clickhouse_open_files_soft"))
        if nofile and nofile < 500000:
            add("warning", "host", f"open files soft limit {nofile} (< 500000)", "host_info.json", "HC-10.5")
        swap_used = (num(memi.get("swap_total_bytes")) or 0) - (num(memi.get("swap_free_bytes")) or 0)
        if swap_used > 0:
            add("info", "host", f"swap in use: {human(swap_used)}", "host_info.json", "HC-5.6")
        cpus = num(hi.get("cpu", {}).get("logical_cpus"))
        load = hi.get("cpu", {}).get("load_avg_1_5_15") or []
        if cpus and load and num(load[0]) and num(load[0]) > 2 * cpus:
            add("warning", "host", f"load average {load[0]} on {cpus} CPUs", "host_info.json", "HC-5.5")
        if not hi.get("os", {}).get("available") or not hi.get("cpu", {}).get("available"):
            add("info", "host", "host_info.json is degraded (sections unavailable) — likely collected off the server; ignore host facts", str(hi.get("notes")), "HC-0")
    elif out["mode"] != "gov":
        out["notes"].append("host_info.json absent (cloud default, or -host-info off)")

    # ---- changed settings (collected since Sept 2026; server_settings needs >= 23.4)
    for fname, key in (("system.settings_*.jsonl", "settings_changed"), ("system.server_settings_*.jsonl", "server_settings_changed"),
                       ("system.merge_tree_settings_*.jsonl", "merge_tree_settings_changed")):
        rows = read_jsonl(first(fname, base))
        if rows:
            changed = [r for r in rows if num(r.get("changed")) == 1]
            out[key] = [{"name": r.get("name"), "value": r.get("value"), "default": r.get("default")} for r in changed]
            watch = {"max_server_memory_usage_to_ram_ratio", "max_memory_usage", "max_concurrent_queries", "background_pool_size",
                     "background_fetches_pool_size", "background_schedule_pool_size", "number_of_free_entries_in_pool_to_execute_mutation", "compatibility",
                     "wait_for_async_insert", "parallel_distributed_insert_select", "mark_cache_size", "uncompressed_cache_size",
                     "parts_to_throw_insert", "parts_to_delay_insert", "shared_merge_tree_parts_load_batch_size", "shared_merge_tree_leader_update_period_seconds"}
            hits = [f"{r.get('name')}={r.get('value')}" for r in changed if r.get("name") in watch]
            if hits:
                kind = "server " if "server" in key else ("MergeTree " if "merge_tree" in key else "")
                add("info", "settings", f"{len(changed)} changed {kind}settings; notable: " + ", ".join(hits[:8]), fname, "HC-10.8")

    # ---- query_analysis/ (only with --query-id / --normalized-query-hash)
    qa_dir = os.path.join(base, "query_analysis")
    if os.path.isdir(qa_dir):
        qa = {"files": {}, "empty_not_applicable": []}
        for f in sorted(os.listdir(qa_dir)):
            rows = line_count(os.path.join(qa_dir, f)) if f.endswith(".jsonl") else None
            qa["files"][f] = rows
        det = read_jsonl(first("query_details_*.jsonl", qa_dir))
        if det:
            d = det[0]
            tables = d.get("tables") or []
            qa["query_id"] = d.get("query_id")
            qa["query_kind"] = d.get("query_kind")
            qa["user"] = d.get("user")
            qa["is_initial_query"] = num(d.get("is_initial_query"))
            qa["tables"] = tables
            qa["duration_ms"] = num(d.get("query_duration_ms"))
            qa["read_rows"] = num(d.get("read_rows"))
            qa["memory"] = d.get("memory_usage_human")
            table_function = any(str(t).startswith("_table_function.") for t in tables)
            qa["shape"] = ("worker sub-query of a distributed statement" if qa["is_initial_query"] == 0 else
                           "table-function query (no MergeTree parts)" if table_function else "MergeTree read")
            if qa["is_initial_query"] == 0:
                add("info", "query-analysis", "the analysed hash is a WORKER sub-query (is_initial_query = 0): its executions are shards of one distributed statement — compare per-replica shares, not slow vs fast runs; find the parent via initial_query_id in text_log_full", f"tables={tables}", "step 3")
            if table_function:
                qa["empty_not_applicable"] += [f for f in qa["files"] if f.startswith(("text_log_parts", "tables_for_query")) and qa["files"][f] == 0]
        pe = read_jsonl(first("profile_events_*.jsonl", qa_dir))
        if pe:
            ev = {r.get("metric"): num(r.get("value")) or 0 for r in pe}
            # wall = query_duration_ms; RealTimeMicroseconds is summed across threads and overstates it
            wall = (qa.get("duration_ms") or 0) * 1000 or (ev.get("RealTimeMicroseconds") or 0)
            qa["real_time_threads_seconds"] = round((ev.get("RealTimeMicroseconds") or 0) / 1e6, 1)
            budget = {}
            for k in ("OSCPUVirtualTimeMicroseconds", "OSCPUWaitMicroseconds", "NetworkSendElapsedMicroseconds", "NetworkReceiveElapsedMicroseconds",
                      "ParquetFetchWaitTimeMicroseconds", "ReadBufferFromS3Microseconds", "S3ReadMicroseconds", "DiskReadElapsedMicroseconds",
                      "DiskWriteElapsedMicroseconds", "ZooKeeperWaitMicroseconds"):
                if ev.get(k):
                    budget[k] = {"seconds": round(ev[k] / 1e6, 1), "pct_of_wall": round(100 * ev[k] / wall, 1) if wall else None}
            qa["wall_seconds"] = round(wall / 1e6, 1) if wall else None
            qa["time_budget"] = dict(sorted(budget.items(), key=lambda kv: -kv[1]["seconds"]))
            qa["selected_parts"] = ev.get("SelectedParts")
            qa["selected_marks"] = ev.get("SelectedMarks")
            qa["network_send_bytes"] = ev.get("NetworkSendBytes")
            cpu, wait = ev.get("OSCPUVirtualTimeMicroseconds") or 0, ev.get("OSCPUWaitMicroseconds") or 0
            if cpu and wait > 0.5 * cpu:
                add("warning", "query-analysis", f"CPU wait ≈ {round(100 * wait / cpu)}% of CPU used — the execution was CPU-throttled/contended", "profile_events OSCPUWaitMicroseconds vs OSCPUVirtualTimeMicroseconds", "P-22")
            ns = ev.get("NetworkSendElapsedMicroseconds") or 0
            if wall and ns > 0.5 * wall:
                add("warning", "query-analysis", f"network send is {round(100 * ns / wall)}% of wall time — rows are being shipped to the initiator/client (distributed INSERT SELECT? consider parallel_distributed_insert_select = 2)", f"NetworkSendBytes={human(ev.get('NetworkSendBytes'))}", "P-56")
        ex = read_jsonl(first("executions_timeline_*.jsonl", qa_dir))
        if ex:
            hosts = {r.get("hostname") for r in ex}
            ts = [parse_dt(r.get("ts")) for r in ex]
            ts = [t for t in ts if t]
            span_min = (max(ts) - min(ts)).total_seconds() / 60 if ts else None
            qa["executions"] = len(ex)
            qa["hosts"] = len(hosts)
            qa["span_minutes"] = round(span_min, 1) if span_min is not None else None
            if len(ex) > 1 and len(hosts) == len(ex) and span_min is not None and span_min < 60:
                qa["runs_or_shards"] = "shards (one per host within an hour — data skew, not regression)"
            else:
                qa["runs_or_shards"] = "runs"
        for f, rows in qa["files"].items():
            if rows == 0 and f.startswith("failed_"):
                qa["empty_not_applicable"].append(f)
        out["query_analysis"] = qa

    if out["mode"] == "gov":
        out["notes"].append("gov mode: identifiers are SHA-256 hashes; text, config, host facts and logs are withheld by design")

    sev_rank = {"critical": 0, "warning": 1, "info": 2}
    findings.sort(key=lambda f: sev_rank.get(f["severity"], 3))
    return out


# ----------------------------------------------------------------------------- rendering

def render_md(o) -> str:
    L = []
    L.append(f"# Bundle inspection — {o['bundle']}")
    L.append("")
    L.append(f"- ClickHouse version: **{o.get('version') or 'unknown'}** · mode: **{o['mode']}** · collected: {o.get('collected_at') or '?'} (collector local time)")
    if o.get("run"):
        r = o["run"]
        bits = []
        if r.get("node"): bits.append(f"node **{r['node']}**")
        if r.get("target"): bits.append(f"collected via {r['target']}")
        if r.get("uptime"): bits.append(f"server up {r['uptime']} at collection")
        if r.get("collection"): bits.append(f"collection: {r['collection']}")
        if bits: L.append("- " + " · ".join(bits))
    if o.get("pools"):
        L.append("- background pools (last 24 h, hourly avg vs size): " + " · ".join(
            f"{k} {v['max_avg']}/{v['size'] if v.get('size') else '?'}" + (f" ({v['hours_saturated_24h']} h saturated)" if v.get("hours_saturated_24h") else "")
            for k, v in o["pools"].items()))
    if o.get("pools_by_host"):
        p = o["pools_by_host"]
        bits = [f"{p['hosts']} host(s)"]
        if p.get("saturated"):
            bits.append("saturated on: " + ", ".join(f"{k} {v}" for k, v in p["saturated"].items()))
        if p.get("size_steps"):
            bits.append(f"{len(p['size_steps'])} live pool-size step(s)")
        if p.get("elections_per_s_max") is not None:
            bits.append(f"leader elections ≤ {p['elections_per_s_max']}/s")
        L.append("- per-host pools (3 days, metric_log_by_host): " + " · ".join(bits))
    if o.get("shared_tables"):
        st = o["shared_tables"]
        line = f"- Shared*MergeTree tables: {st['total']} · empty {st['empty']} · under 100 rows {st['under_100_rows']}"
        if o.get("smt_settings"):
            ss = o["smt_settings"]
            line += f" · parts_load_batch_size {ss['parts_load_batch_size']} · leader_update_period {ss['leader_update_period_seconds']} s (≈ {ss['estimated_elections_per_s']} elections/s)"
        L.append(line)
    qw = o.get("query_log_window")
    if qw:
        L.append(f"- query_log window: {qw['from']} → {qw['to']} ({qw['hour_buckets']} hour buckets)")
    tw = o.get("text_log_window")
    if tw:
        L.append(f"- text_log slice: {tw['rows']} rows, {tw['from']} → {tw['to']}")
    if o.get("host"):
        h = o["host"]
        if h.get("cpus") is not None:
            L.append(f"- host: {h.get('hostname')} · {h.get('distro')} · kernel {h.get('kernel')} · {h.get('cpus')} CPUs, load {h.get('load')} · RAM {h.get('ram')} (available {h.get('available')})")
        else:
            L.append(f"- host: {h.get('hostname')} — host_info.json degraded ({'; '.join(h.get('notes') or []) or 'sections unavailable'})")
    if o.get("active_parts") is not None:
        L.append(f"- active parts: {o['active_parts']}" + (" · largest dbs: " + ", ".join(f"{d['database']}={d['human']}" for d in o.get("bytes_by_database_top3", [])) if o.get("bytes_by_database_top3") else ""))
    if o.get("metric_log"):
        m = o["metric_log"]
        L.append(f"- metric_log: {m['hours']} h · peak hourly avg tracked memory {m['max_avg_memory_tracking']} · merge pool max {m['max_merge_pool_tasks']} ({m['hours_pool_at_max']} h at max) · zk_hw_exceptions {m['zk_hw_exceptions_total']}")
    if o.get("query_log"):
        q = o["query_log"]
        codes = ", ".join(f"{c['name']}({c['code']})={c['count']}" for c in q["top_exception_codes"]) or "none"
        L.append(f"- query_log: {q['queries']} finished/failed queries in window · {q['exceptions']} exceptions · top codes: {codes}")
    if o.get("query_views_log"):
        v = o["query_views_log"]
        L.append(f"- query_views_log: {v['views']} materialized view(s) · {v['executions']} execution(s) · "
                 f"{v['written_rows']} rows written · {v['views_failing']} view(s) with failed pushes · "
                 f"{v['views_never_wrote']} view(s) that read but never wrote")
    if o.get("execution_log"):
        x = o["execution_log"]
        L.append(f"- collectors: {x['ok']}/{x['collectors']} ok in {x['total_s']} s of query time · slowest: {', '.join(x['slowest'])}"
                 + (f" · failed: {'; '.join(x['failed'])}" if x['failed'] else ""))
    if o.get("uptime_seconds") is not None or o.get("databases"):
        bits = []
        if o.get("uptime_seconds") is not None:
            bits.append(f"server uptime {round(o['uptime_seconds'] / 3600, 1)} h (denominator for system.errors / system.events)")
        if o.get("databases"):
            bits.append("databases by engine: " + ", ".join(f"{k}={v}" for k, v in sorted(o["databases"].items(), key=lambda kv: -kv[1])))
        L.append("- " + " · ".join(bits))
    if o.get("error_log_top"):
        L.append("- error_log (7 days, all threads incl. background): " + ", ".join(f"{e['name']}({e['code']})={e['count']}" for e in o["error_log_top"]))
    if o.get("text_log_histogram"):
        t = o["text_log_histogram"]
        L.append(f"- text_log histogram: Error-level lines in {t['error_hours']} hour(s) · peak {t['peak_errors']} at {t['peak_hour']} (median hour {t['median_errors']}) · top classes: {', '.join(t['top_classes'])}")
    if o.get("empty_files"):
        L.append(f"- empty files: {', '.join(o['empty_files'])}")
    for key, label in (("settings_changed", "query/profile settings changed"), ("server_settings_changed", "server settings changed"),
                       ("merge_tree_settings_changed", "MergeTree settings changed")):
        if o.get(key) is not None:
            names = ", ".join(f"{r['name']}={r['value']}" for r in o[key][:12])
            L.append(f"- {label}: {len(o[key])}" + (f" — {names}" + (" …" if len(o[key]) > 12 else "") if o[key] else ""))
    if o.get("query_analysis"):
        qa = o["query_analysis"]
        L.append("")
        L.append("## Query analysis")
        L.append(f"- focus: `{qa.get('query_id')}` · {qa.get('query_kind')} · user {qa.get('user')} · shape: **{qa.get('shape')}** · tables {qa.get('tables')}")
        L.append(f"- wall {qa.get('wall_seconds')} s (thread-summed real time {qa.get('real_time_threads_seconds')} s) · read_rows {qa.get('read_rows')} · memory {qa.get('memory')} · SelectedParts {qa.get('selected_parts')} · SelectedMarks {qa.get('selected_marks')} · NetworkSendBytes {human(qa.get('network_send_bytes')) if qa.get('network_send_bytes') else '?'}")
        if qa.get("time_budget"):
            L.append("- time budget: " + ", ".join(f"{k.replace('Microseconds','')} {v['seconds']} s ({v['pct_of_wall']}%)" for k, v in qa["time_budget"].items()))
        if qa.get("executions"):
            L.append(f"- executions in window: {qa['executions']} on {qa['hosts']} host(s) over {qa.get('span_minutes')} min → {qa.get('runs_or_shards')}")
        if qa.get("empty_not_applicable"):
            L.append(f"- empty because not applicable to this shape: {', '.join(qa['empty_not_applicable'])}")

    for n in o.get("notes", []):
        L.append(f"- note: {n}")
    L.append("")
    if o.get("alerts") is not None:
        fired = [a for a in o["alerts"] if a["state"] == "fired"]
        errored = [a for a in o["alerts"] if a["state"] == "error"]
        skipped = [a for a in o["alerts"] if a["state"] == "skipped"]
        L.append(f"## Alerts — {len(fired)} fired, {len(errored)} could not run, {len(skipped)} not applicable, {len(o['alerts'])} total")
        for a in fired:
            L.append(f"- **{a['severity']}** `{a['name']}` — {a['instances']} instance(s)")
        L.append("")
    L.append(f"## Findings ({len(o['findings'])})")
    if not o["findings"]:
        L.append("- none from the deterministic checks — continue with health-checks.md HC-1…HC-11")
    for f in o["findings"]:
        ev = f" — {f['evidence']}" if f["evidence"] else ""
        chk = f" [{f['check']}]" if f["check"] else ""
        L.append(f"- **{f['severity']}** ({f['area']}) {f['message']}{ev}{chk}")
    L.append("")
    if o.get("incident_hours"):
        L.append("## Incident timeline — hours with elevated failures, stalled merges or Keeper loss")
        L.append("| hour | queries | exceptions | top codes | new parts | merges | failed bg ops | zk hw exc | zk tx % of median | flags |")
        L.append("|---|---|---|---|---|---|---|---|---|---|")
        for t in o["incident_hours"]:
            pct = "" if t.get("tx_pct") is None else f"{t['tx_pct']}%"
            L.append(f"| {t['hour']} | {t['queries']} | {t['exceptions']} | {t['top_codes']} | {t['new_parts']} | {t['merges']} | {t['failed_bg']} | {t['zk_hw']} | {pct} | {t['flags']} |")
        L.append("")
    if o.get("top_views"):
        L.append("## Materialized views by execution count")
        L.append("| view | executions | written rows | zero-write % | failed pushes | median peak mem | max ms |")
        L.append("|---|---|---|---|---|---|---|")
        for t in o["top_views"]:
            L.append(f"| {t['view']} | {t['executions']} | {t['written_rows']} | {t['zero_write_pct']}% | "
                     f"{t['failures']} | {t['median_peak_mem']} | {t['max_ms']} |")
        L.append("")
    if o.get("top_partitions"):
        L.append("## Top partitions by active parts")
        L.append("| database | table | partition | parts | level-0 | avg rows/part |")
        L.append("|---|---|---|---|---|---|")
        for t in o["top_partitions"]:
            L.append(f"| {t['database']} | {t['table']} | {t['partition_id']} | {t['parts']} | {t['l0_parts']} | {t['avg_rows']} |")
        L.append("")
    if o.get("top_errors"):
        L.append("## system.errors (cumulative since server start)")
        L.append("| code | name | count | last seen |")
        L.append("|---|---|---|---|")
        for e in o["top_errors"]:
            L.append(f"| {e['code']} | {e['name']} | {e['count']} | {e['last']} |")
        L.append("")
    L.append("## Files")
    L.append("| file | bytes | rows |")
    L.append("|---|---|---|")
    for f in o["files"]:
        L.append(f"| {f['file']} | {f['bytes']} | {f.get('rows', '')} |")
    return "\n".join(L)


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("path", help="clickhouse_diagnostic_*.tar.gz (or the older clickhouse_backup_*.tar.gz) or an extracted bundle directory")
    ap.add_argument("--json", action="store_true", help="emit JSON instead of markdown")
    ap.add_argument("--extract-to", help="directory to extract the archive into (default: a new temp dir)")
    args = ap.parse_args()

    path = os.path.abspath(args.path)
    if not os.path.exists(path):
        die(f"{path} does not exist")
    if os.path.isfile(path):
        dest = args.extract_to or tempfile.mkdtemp(prefix="chdiag_")
        os.makedirs(dest, exist_ok=True)
        repaired_separators = safe_extract(path, dest)
        base = find_run_dir(dest)
        extracted_to = dest
    else:
        # Renaming the files would repair them — and modify the evidence. The
        # original archive can be repaired while extracting into a new
        # directory, so point there instead.
        if _extracted_windows_bundle(path):
            die(f"{path} was extracted from an archive packed by a Windows build of the collector: "
                "its files are named like clickhouse_backup_<ts>\\system.version_<ts>.jsonl and cannot "
                "be read in place without renaming the evidence. Run the pre-pass on the original "
                ".tar.gz instead — it repairs the names while extracting into a new directory.")
        repaired_separators = False
        base = find_run_dir(path)
        extracted_to = None

    require_jsonl(base)
    result = analyse(base)
    if repaired_separators:
        result["notes"].insert(0, WINDOWS_SEPARATOR_NOTE)
    result["path"] = base
    if extracted_to:
        result["extracted_to"] = extracted_to
    if args.json:
        print(json.dumps(result, indent=2, default=str))
    else:
        print(render_md(result))
        if extracted_to:
            print(f"\n(extracted to {extracted_to} — reuse this directory for the SQL recipes)")


if __name__ == "__main__":
    main()
