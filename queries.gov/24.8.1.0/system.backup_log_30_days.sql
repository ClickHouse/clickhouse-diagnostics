-- tier: essential
-- essential-lookback: 10d
-- One row per backup / restore operation over the window, from backup_log
-- (persistent, unlike system.backups). Each operation logs a start row
-- (CREATING_BACKUP / RESTORING, end_time = 1970-01-01, counters 0) and a
-- terminal one; final_status is the latest, the duration counts terminal
-- operations only (a start row alone would give about -56 years). An
-- operation whose final_status is still a start status was killed (restart,
-- crash, pod drain) or is running — system.backups says which.
-- merge(system, '^backup_log'): servers rotate the table to backup_log_N on
-- schema changes, and history lives there too. The table stays tiny (two
-- rows per operation), so an essential run keeps 10 days, not 1: a daily
-- schedule needs more than one run to judge. No root file: backup_log arrived
-- around 23.9 and this collector's floor is 23.12; query_id and event_time from 24.8.
-- Gov: host, destination, base backup and query id hashed; the error text is
-- not collected, its code is.
SELECT
    hostname,
    id,
    any(name) AS name,
    any(base_backup_name) AS base_backup_name,
    any(query_id) AS query_id,
    if(countIf(status IN ('RESTORING', 'RESTORED', 'RESTORE_FAILED', 'RESTORE_CANCELLED')) > 0, 'restore', 'backup') AS operation,
    argMax(status, ts) AS final_status,
    argMax(has_error, ts) AS has_error,
    argMax(error_code, ts) AS error_code,
    count() AS log_rows,
    toString(min(started)) AS start_time,
    if(max(ended) > toDateTime64(0, 6), toString(max(ended)), '') AS end_time,
    if(max(ended) > toDateTime64(0, 6), dateDiff('millisecond', min(started), max(ended)), NULL) AS duration_ms,
    argMax(num_files, ts) AS num_files,
    argMax(total_size, ts) AS total_size,
    argMax(num_entries, ts) AS num_entries,
    argMax(uncompressed_size, ts) AS uncompressed_size,
    argMax(compressed_size, ts) AS compressed_size,
    argMax(files_read, ts) AS files_read,
    argMax(bytes_read, ts) AS bytes_read
FROM
(
    SELECT
        hex(SHA256(concat(bl.hostname, '%salt%'))) AS hostname,
        bl.id AS id,
        hex(SHA256(concat(bl.name, '%salt%'))) AS name,
        if(bl.base_backup_name = '', '', hex(SHA256(concat(bl.base_backup_name, '%salt%')))) AS base_backup_name,
        if(bl.query_id = '', '', hex(SHA256(concat(bl.query_id, '%salt%')))) AS query_id,
        toString(bl.status) AS status,
        bl.event_time_microseconds AS ts,
        bl.error != '' AS has_error,
        if(position(bl.error, 'Code: ') > 0,
       toUInt32OrZero(splitByNonAlpha(substring(bl.error, position(bl.error, 'Code: ') + 6))[1]), 0) AS error_code,
        bl.start_time AS started,
        bl.end_time AS ended,
        bl.num_files AS num_files,
        bl.total_size AS total_size,
        bl.num_entries AS num_entries,
        bl.uncompressed_size AS uncompressed_size,
        bl.compressed_size AS compressed_size,
        bl.files_read AS files_read,
        bl.bytes_read AS bytes_read
    FROM merge(system, '^backup_log') AS bl
    WHERE bl.event_date >= toDate({from:30d}) AND bl.event_time_microseconds <= {to:now}
)
GROUP BY hostname, id
ORDER BY start_time DESC
LIMIT 2000
