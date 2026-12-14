-- tier: essential
-- needs: keeper
-- needs: lag_scope
-- How stale each replica's view of the chosen tables' parts is (26.6+):
-- virtual_parts_last_update_delay_from_now = seconds since the replica last
-- refreshed its list of the table's parts; _from_last_change = how far
-- behind the latest change that refresh was; outdated_parts_in_keeper =
-- outdated parts still registered in Keeper. Measured on 26.6: each of
-- these columns costs about 4 Keeper requests per table per replica, so they
-- are read for the lag scope only (≤ 20 tables).
SELECT
    hostName()                                          AS hostname,
    database,
    table,
    is_parts_update_leader,
    virtual_parts_last_update_delay_from_now,
    virtual_parts_last_update_delay_from_last_change,
    outdated_parts_in_keeper,
    absolute_delay,
    queue_size
FROM clusterAllReplicas(default, system.replicas)
WHERE engine LIKE 'Shared%' AND {lag_scope}
ORDER BY database, table, hostname
