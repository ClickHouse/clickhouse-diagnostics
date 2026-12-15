-- tier: essential
-- One row per hour, event, table and partition, summed over the replicas.
-- Keyed by host as well, every table repeats once per replica: three days of a
-- 30-replica SharedMergeTree cluster were 24 M rows and 7.8 GiB, 17 times the
-- rows without the host. So the host is kept only where it names something to
-- act on — a row with an error — and `replicas` counts the hosts that logged the
-- event (fewer than the cluster has = some replica did not fetch or merge that
-- table in that hour). The per-replica totals are in
-- system.part_log_by_host_3_days; one table on one replica, per minute, is in
-- system.part_log_lag_tables_by_minute for the tables with trouble.
-- Window: 3 days. part_log records every part event (NewPart, MergeParts, DownloadPart,
-- RemovePart …) and reaches tens of GiB per week on a busy replica; three days keep a baseline around an incident at a fraction of the scan.
-- Hourly per host, like the 23.11+ variant (hostName(): part_log has no
-- hostname column before 23.11), so the alert checks read the same shape
-- on every version.
SELECT
    toStartOfInterval(event_time, toIntervalHour(1)) AS time,
    event_type,
    merge_reason,
    partition_id,
    if(error != 0, hostName(), '') AS hostname,
    concat(database, '.', table) AS table_name,
    error,
    any(pl.exception) AS exception,
    uniqExact(pl.exception) AS distinct_exceptions,
    sum(peak_memory_usage) AS peak_memory_usage,
    sum(duration_ms) AS duration_ms,
    sum(size_in_bytes) AS size_in_bytes,
    count() as count,
    uniqExact(hostName()) AS replicas
FROM clusterAllReplicas(default, system.part_log) AS pl
-- part_name is deliberately NOT collected at all, in either form.
--
-- As a GROUP BY key it is fatal: it is unique per part, so keying on it turns
-- this "aggregate" into a row-for-row copy of system.part_log (868 rows for
-- 868 events on a toy dataset; millions over 7 days of production). That is
-- the regression this file exists to avoid, so do not add it back as a key.
--
-- Sampled with any(part_name) it is merely useless: one arbitrary part out of
-- however many the group covers, with nothing to say why that one was picked.
-- It is not a handle you can troubleshoot from. The useful grain is
-- bucket x table x event_type x merge_reason x partition x error, and
-- partition_id is the identifier to follow up on.
-- distinct_exceptions is the denominator for any(exception). Because the
-- error code IS a group key, every row in a group shares it, so the sampled
-- message is representative rather than arbitrary — but the text still varies
-- with whatever identifier it embeds, and one message cannot say whether it
-- stands for 1 failure or 400 identical ones. uniqExact gives that in a single
-- integer, with no extra rows: 40 events / 1 distinct message is one recurring
-- fault, 40 / 40 is forty different ones that happen to share a code.
--
-- any()/uniqExact() read the column through the `pl.` table alias on purpose.
-- `any(exception) AS exception` puts `exception` in the query's alias scope,
-- and aliases are global, so a bare `uniqExact(exception)` resolves to that
-- aggregate rather than the column and the server rejects the query outright:
-- "Aggregate function any(exception) AS exception is found inside another
-- aggregate function" (ILLEGAL_AGGREGATION 184, hit on 26.7). Reordering the
-- projection does not help. Qualifying sidesteps the alias entirely; verified
-- on 22.8.21.38, 23.7.5.30 and 26.7.5.10.
--
-- Deliberately NOT a group key. Verified on 26.7: 8 UNKNOWN_DATABASE events
-- produced 8 distinct messages (each names its own database), and grouping on
-- the text turned 13 aggregated events into 13 rows — a row-for-row copy of
-- the source, the same trap part_name had.
WHERE (event_time > {from:3d} AND event_time <= {to:now})
GROUP BY time, event_type, merge_reason, partition_id, hostname, table_name, error
