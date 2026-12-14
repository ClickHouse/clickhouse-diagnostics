-- tier: essential
-- Queries per host, 10 minutes and query kind over the last day: count,
-- failures, rows and bytes written, time spent. query_log_by_hour_7_days is
-- cluster-wide per hour; this places an insert surge or a failure burst on
-- one replica. All kinds are kept (a filter on the kind names would put
-- DDL words in a string literal, which the query check refuses).
-- Rows: hosts × 144 × kinds (about ten).
SELECT
    toStartOfTenMinutes(event_time)     AS time,
    hostName()                          AS hostname,
    query_kind,
    count()                             AS queries,
    countIf(exception_code != 0)        AS failed,
    sum(written_rows)                   AS written_rows,
    sum(written_bytes)                  AS written_bytes,
    sum(query_duration_ms)              AS query_duration_ms
FROM clusterAllReplicas(default, system.query_log)
WHERE event_date >= toDate({from:1d}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:1d} AND event_time <= {to:now}
  AND type != 'QueryStart'
GROUP BY time, hostname, query_kind
ORDER BY time, hostname, query_kind
LIMIT 100000
