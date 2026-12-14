-- tier: essential
-- SharedMergeTree replica state per host (26.6+): who leads part updates and
-- merge coordination, and how far behind each replica is. Only columns that
-- send no Keeper request — measured on 26.6 (aggregated_zookeeper_log,
-- StorageSharedMergeTree::getStatus): virtual_parts_last_update_delay_* and
-- outdated_parts_in_keeper cost about 4 Keeper requests per table per
-- replica, so they are read for the lag scope only
-- (replicas_smt_lag_tables). Problem rows first, 200 per host.
SELECT
    hostName()                                          AS hostname,
    database,
    table,
    is_parts_update_leader,
    merge_coordinator_replica,
    toString(last_queue_update)                         AS last_queue_update,
    absolute_delay,
    inserts_in_queue,
    queue_size
FROM clusterAllReplicas(default, system.replicas)
WHERE engine LIKE 'Shared%'
ORDER BY absolute_delay DESC, queue_size DESC, database, table
LIMIT 200 BY hostname
