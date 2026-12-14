-- tier: essential
-- How each replica learns about and fetches new parts, per host and 10
-- minutes over the last day (SharedMergeTree, 26.6+; every name below was
-- checked on 26.6). Reads to tell apart:
--   * a replica that did not LEARN about new parts: VirtualPartsUpdates*
--     — FromPeer (from the parts-update leader) vs FromZooKeeper, PeerNotFound
--     (no leader to ask), UpdateMicroseconds; leader elections won / lost /
--     SkippedByBudget, leader locks held;
--   * a replica that learned and FETCHED slowly: DataPartsFetch* (attempts,
--     from peer / S3), HandleFetchPartsMicroseconds, the SharedMergeTreeFetch
--     gauge, the fetch pool;
--   * the cost around it: replica-set updates from Keeper, the parts killer,
--     coordinated merges, Keeper transactions / wait / hardware exceptions,
--     watches, sessions, schedule and merge pools, memory.
-- Current system.metric_log only: these are named columns, and a
-- metric_log_N kept from before an upgrade may lack some — merge() would
-- take one structure and fail. Rows: hosts × 144.
SELECT
    hostName()                                                                         AS hostname,
    toStartOfTenMinutes(event_time)                                                    AS time,
    count()                                                                            AS samples,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdates)                               AS vp_updates,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesFromZooKeeper)                  AS vp_updates_from_keeper,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesFromZooKeeperMicroseconds)      AS vp_updates_from_keeper_us,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesFromPeer)                       AS vp_updates_from_peer,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesFromPeerMicroseconds)           AS vp_updates_from_peer_us,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesPeerNotFound)                   AS vp_peer_not_found,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesByLeader)                       AS vp_updates_as_leader,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesForMergesOrStatus)              AS vp_updates_for_merges_or_status,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdateMicroseconds)                    AS vp_update_us,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesLeaderSuccessfulElection)       AS leader_elections_won,
    sum(ProfileEvent_SharedMergeTreeVirtualPartsUpdatesLeaderFailedElection)           AS leader_elections_lost,
    sum(ProfileEvent_SharedMergeTreePartsUpdateLeaderElectionsSkippedByBudget)         AS leader_elections_skipped_budget,
    max(CurrentMetric_SharedMergeTreePartsUpdateLeaderLocksHeld)                       AS leader_locks_held,
    sum(ProfileEvent_SharedMergeTreeReplicaSetUpdateTaskRuns)                          AS replica_set_task_runs,
    sum(ProfileEvent_SharedMergeTreeReplicaSetUpdatesFromZooKeeper)                    AS replica_set_updates,
    sum(ProfileEvent_SharedMergeTreeReplicaSetUpdatesFromZooKeeperMicroseconds)        AS replica_set_updates_us,
    sum(ProfileEvent_SharedMergeTreeReplicaSetUpdatesFromZooKeeperRequests)            AS replica_set_keeper_requests,
    sum(ProfileEvent_SharedMergeTreeDataPartsFetchAttempt)                             AS fetch_attempts,
    sum(ProfileEvent_SharedMergeTreeDataPartsFetchFromPeer)                            AS fetch_from_peer,
    sum(ProfileEvent_SharedMergeTreeDataPartsFetchFromPeerMicroseconds)                AS fetch_from_peer_us,
    sum(ProfileEvent_SharedMergeTreeDataPartsFetchFromS3)                              AS fetch_from_s3,
    sum(ProfileEvent_SharedMergeTreeHandleFetchPartsMicroseconds)                      AS handle_fetch_us,
    max(CurrentMetric_SharedMergeTreeFetch)                                            AS fetches_running,
    sum(ProfileEvent_SharedMergeTreeScheduleDataProcessingJob)                         AS data_processing_jobs,
    sum(ProfileEvent_SharedMergeTreeScheduleDataProcessingJobMicroseconds)             AS data_processing_job_us,
    sum(ProfileEvent_SharedMergeTreePartsKillerRuns)                                   AS parts_killer_runs,
    sum(ProfileEvent_SharedMergeTreePartsKillerParts)                                  AS parts_killer_parts,
    sum(ProfileEvent_SharedMergeTreePartsKillerPartsMicroseconds)                      AS parts_killer_us,
    max(CurrentMetric_SharedMergeTreeOutdatedPartsInKeeper)                            AS outdated_parts_in_keeper,
    max(CurrentMetric_CoordinatedMergesCoordinatorRunningMerges)                       AS coord_running_merges,
    max(CurrentMetric_CoordinatedMergesCoordinatorAssignedMerges)                      AS coord_assigned_merges,
    max(CurrentMetric_CoordinatedMergesWorkerAssignedMerges)                           AS worker_assigned_merges,
    sum(ProfileEvent_CoordinatedMergesMergeCoordinatorFetchMetadataMicroseconds)       AS coord_fetch_metadata_us,
    sum(ProfileEvent_CoordinatedMergesMergeAssignmentRequestMicroseconds)              AS merge_assignment_request_us,
    sum(ProfileEvent_ZooKeeperTransactions)                                            AS zk_transactions,
    sum(ProfileEvent_ZooKeeperWaitMicroseconds)                                        AS zk_wait_us,
    sum(ProfileEvent_ZooKeeperHardwareExceptions)                                      AS zk_hw_exceptions,
    max(CurrentMetric_ZooKeeperWatch)                                                  AS zk_watches,
    max(CurrentMetric_ZooKeeperSession)                                                AS zk_sessions,
    max(CurrentMetric_BackgroundSchedulePoolTask)                                      AS schedule_pool_tasks,
    max(CurrentMetric_BackgroundFetchesPoolTask)                                       AS fetch_pool_tasks,
    max(CurrentMetric_BackgroundMergesAndMutationsPoolTask)                            AS merge_pool_tasks,
    max(CurrentMetric_MemoryTracking)                                                  AS memory_tracking
FROM clusterAllReplicas(default, system.metric_log)
WHERE event_date >= toDate({from:1d}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:1d} AND event_time <= {to:now}
GROUP BY hostname, time
ORDER BY hostname, time
LIMIT 20000
