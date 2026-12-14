-- needs: lag_scope
-- Insert propagation lag of the chosen tables (the query core engineers run
-- by hand): for each part created on one replica in the window (NewPart),
-- how long every other replica took to download it (DownloadPart), per
-- table and hour after that replica's last restart. A download by a
-- replica that restarted between the part's creation and the download is
-- catch-up after downtime, not lag, and is left out. Restarts come from
-- the Uptime metric (start = event_time - Uptime, samples < 1 h old).
-- Blind spots: a part no replica downloaded within the window is not
-- counted (virtual_parts_vs_parts_lag_tables shows those); and a replica
-- that fell behind usually fetches the MERGED part instead of the inserted
-- ones, which has no NewPart to match, so a long stall shows only its last
-- few parts here — asynchronous_metric_log_lag_by_minute_1_day (delay per
-- minute) and part_log_lag_tables_by_minute (downloads per minute) show its
-- length. Measured on a 150 s stall: 5 of 15 inserts matched, max 63 s.
-- Part names repeat across shards (block numbers are per replication
-- group), so each download is matched to the latest creation of that name
-- before it (ASOF JOIN), not to the earliest anywhere.
-- Cloud only: it needs every replica's part_log. Both sides are read as
-- subqueries over clusterAllReplicas, limited to the chosen tables, and
-- joined on the initiator (joining a fan-out to a fan-out would run the
-- right side on every replica). Window: 2 h by default (a 30-replica
-- cluster logs ~1.7 M DownloadPart an hour); -from/-to override it. As in
-- the core engineers' query, parts are those created in the window, and
-- downloads and restarts are read until 3 h after its end (never past now),
-- failed downloads (error != 0) left out,
-- so a part created near the end still finds its downloads. Note: on
-- SharedMergeTree over shared storage (e.g. ClickHouse Cloud) replicas
-- rarely download new parts, so this is mostly empty there. ≤ 500 rows.
WITH
restarts AS
(
    SELECT hostname, groupArray(started_at) AS starts
    FROM
    (
        SELECT hostName() AS hostname, min(event_time - toIntervalSecond(toUInt64(value))) AS started_at
        FROM clusterAllReplicas(default, system.asynchronous_metric_log)
        WHERE event_date >= toDate({from:2h}, timezone()) AND event_date <= toDate({to:now} + toIntervalHour(3), timezone()) AND event_time > {from:2h} AND event_time <= {to:now} + toIntervalHour(3) AND event_time <= now()
          AND metric = 'Uptime' AND value < 3600
        GROUP BY hostname, intDiv(toUnixTimestamp(event_time - toIntervalSecond(toUInt64(value))), 600)
    )
    GROUP BY hostname
),
created AS
(
    SELECT DISTINCT database, table, part_name, event_time AS created_at
    FROM clusterAllReplicas(default, system.part_log)
    WHERE event_date >= toDate({from:2h}, timezone()) AND event_date <= toDate({to:now}, timezone()) AND event_time > {from:2h} AND event_time <= {to:now}
      AND event_type = 'NewPart' AND {lag_scope}
),
downloads AS
(
    SELECT hostName() AS hostname, database, table, part_name, event_time AS downloaded_at
    FROM clusterAllReplicas(default, system.part_log)
    WHERE event_date >= toDate({from:2h}, timezone()) AND event_date <= toDate({to:now} + toIntervalHour(3), timezone()) AND event_time > {from:2h} AND event_time <= {to:now} + toIntervalHour(3) AND event_time <= now()
      AND event_type = 'DownloadPart' AND error = 0 AND {lag_scope}
)
SELECT
    database,
    table,
    intDiv(minutes_after_restart, 60)          AS hours_after_restart,
    count()                                    AS downloads,
    max(lag_s)                                 AS max_lag_s,
    quantile(0.99)(lag_s)                      AS p99_lag_s,
    quantile(0.5)(lag_s)                       AS median_lag_s,
    argMax(hostname, lag_s)                    AS worst_replica,
    toString(argMax(downloaded_at, lag_s))     AS worst_at,
    uniqExactIf(hostname, lag_s > 300)         AS replicas_over_5_min
FROM
(
    SELECT
        d.database                                                       AS database,
        d.table                                                          AS table,
        d.hostname                                                       AS hostname,
        d.downloaded_at                                                  AS downloaded_at,
        dateDiff('second', c.created_at, d.downloaded_at)                AS lag_s,
        arrayExists(s -> c.created_at < s AND s <= d.downloaded_at, r.starts) AS catch_up_after_restart,
        if(empty(arrayFilter(s -> s <= d.downloaded_at, r.starts)), NULL,
           dateDiff('minute', arrayMax(arrayFilter(s -> s <= d.downloaded_at, r.starts)), d.downloaded_at)) AS minutes_after_restart
    FROM downloads AS d
    ASOF INNER JOIN created AS c
        ON d.database = c.database AND d.table = c.table AND d.part_name = c.part_name AND d.downloaded_at >= c.created_at
    LEFT JOIN restarts AS r ON d.hostname = r.hostname
)
WHERE NOT catch_up_after_restart
GROUP BY database, table, hours_after_restart
ORDER BY max_lag_s DESC
LIMIT 500
