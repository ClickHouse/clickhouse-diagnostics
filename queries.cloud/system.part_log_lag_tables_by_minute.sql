-- needs: lag_scope
-- Parts created, downloaded and merged per host, table and minute, for the
-- chosen tables only. A replica that stops picking up new parts shows
-- minutes with no downloads while other replicas keep creating parts,
-- followed by a burst. Only minutes with activity produce a row.
-- Window: 6 h by default (-from/-to override). Rows: ≤ 20 tables × hosts ×
-- active minutes, capped at 200 000.
SELECT
    toStartOfMinute(event_time)                              AS time,
    hostName()                                               AS hostname,
    database,
    table,
    countIf(event_type = 'NewPart')                          AS new_parts,
    countIf(event_type = 'DownloadPart')                     AS downloaded_parts,
    countIf(event_type = 'DownloadPart' AND error != 0)      AS failed_downloads,
    countIf(event_type IN ('MergeParts', 'MutatePart'))      AS merged_parts,
    sumIf(duration_ms, event_type = 'DownloadPart')          AS download_ms,
    sumIf(size_in_bytes, event_type = 'NewPart')             AS new_bytes,
    sumIf(size_in_bytes, event_type = 'DownloadPart')        AS downloaded_bytes
FROM clusterAllReplicas(default, system.part_log)
WHERE event_date >= toDate({from:6h}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:6h} AND event_time <= {to:now}
  AND {lag_scope}
GROUP BY time, hostname, database, table
ORDER BY time, hostname, database, table
LIMIT 200000
