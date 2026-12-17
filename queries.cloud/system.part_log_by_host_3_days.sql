-- tier: essential
-- part_log per replica: one row per hour, replica, event, merge reason and
-- error, summed over the tables. The companion of system.part_log_3_days,
-- which in cloud collection is summed over the replicas — together they are a
-- twentieth of the per-table-per-replica file and keep both views: which table
-- (there) and which replica (here). merges_stalled reads this file: new parts
-- with no successful merge is a per-replica test.
--   tables   distinct tables behind the row
-- Window: 3 days, the same as system.part_log_3_days.
SELECT
    toStartOfInterval(event_time, toIntervalHour(1)) AS time,
    hostName() AS hostname,
    event_type,
    merge_reason,
    error,
    uniqExact(database, table) AS tables,
    sum(peak_memory_usage) AS peak_memory_usage,
    sum(duration_ms) AS duration_ms,
    sum(size_in_bytes) AS size_in_bytes,
    count() AS count
FROM clusterAllReplicas(default, system.part_log) AS pl
WHERE (event_time > {from:3d} AND event_time <= {to:now})
GROUP BY time, hostname, event_type, merge_reason, error
