-- tier: essential
-- Replication lag per host per minute over the last day: the max of the
-- server's own Replicas* gauges (asynchronous_metric_log, one sample per
-- update interval). asynchronous_metric_log_replication_3_days has the same
-- series per hour; a lag that moves between replicas within an hour (one
-- node at 58 min, then 20, then another node at 58) only shows at this
-- grain. Restart artefact: in the minutes around a server restart
-- ReplicasMaxAbsoluteDelay can read ~1.7e7 s (an unset timestamp), not lag —
-- compare with system.asynchronous_metrics Uptime per host.
-- metric is the table's primary-key prefix, so only these four series are
-- read. Rows: hosts × 1 440.
SELECT
    hostName()                                             AS hostname,
    toStartOfMinute(event_time)                            AS time,
    maxIf(value, metric = 'ReplicasMaxAbsoluteDelay')      AS max_absolute_delay_s,
    maxIf(value, metric = 'ReplicasMaxQueueSize')          AS max_queue_size,
    maxIf(value, metric = 'ReplicasMaxInsertsInQueue')     AS max_inserts_in_queue,
    maxIf(value, metric = 'ReplicasMaxMergesInQueue')      AS max_merges_in_queue
FROM clusterAllReplicas(default, merge(system, '^asynchronous_metric_log$'))
WHERE metric IN ('ReplicasMaxAbsoluteDelay', 'ReplicasMaxQueueSize', 'ReplicasMaxInsertsInQueue', 'ReplicasMaxMergesInQueue')
  AND event_date >= toDate({from:1d}, timezone()) AND event_date <= toDate({to:now}, timezone()) AND event_time > {from:1d} AND event_time <= {to:now}
GROUP BY hostname, time
ORDER BY hostname, time
LIMIT 100000
