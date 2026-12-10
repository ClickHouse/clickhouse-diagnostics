-- tier: essential
-- Backups and restores this server ran since it started: system.backups is an
-- in-memory list (lost on restart), latest status only, one row per operation.
-- For a running BACKUP, total_size / num_files are what has been written so
-- far; for a RESTORE they are the backup's full size, and files_read /
-- bytes_read its progress. ProfileEvents names the phase that took the time:
-- collecting entries, preparing file infos (checksums), writing metadata.
-- No settings / engine_settings (26.7+): they can carry the destination's
-- credentials. No root file: base_backup_name and ProfileEvents arrived in
-- 23.12, the floor of this collector; query_id from 24.8.
-- Gov: destination, base backup and query id hashed; the error text is not
-- collected, its code is.
SELECT
    b.id AS id,
    hex(SHA256(concat(b.name, '%salt%'))) AS name,
    if(b.base_backup_name = '', '', hex(SHA256(concat(b.base_backup_name, '%salt%')))) AS base_backup_name,
    if(b.query_id = '', '', hex(SHA256(concat(b.query_id, '%salt%')))) AS query_id,
    toString(b.status) AS status,
    b.error != '' AS has_error,
    if(position(b.error, 'Code: ') > 0,
       toUInt32OrZero(splitByNonAlpha(substring(b.error, position(b.error, 'Code: ') + 6))[1]), 0) AS error_code,
    toString(b.start_time) AS start_time,
    if(b.end_time > toDateTime64(0, 6), toString(b.end_time), '') AS end_time,
    b.num_files AS num_files,
    b.total_size AS total_size,
    b.num_entries AS num_entries,
    b.uncompressed_size AS uncompressed_size,
    b.compressed_size AS compressed_size,
    b.files_read AS files_read,
    b.bytes_read AS bytes_read,
    b.ProfileEvents['BackupEntriesCollectorMicroseconds'] AS collect_entries_us,
    b.ProfileEvents['BackupPreparingFileInfosMicroseconds'] AS prepare_file_infos_us,
    b.ProfileEvents['BackupWriteMetadataMicroseconds'] AS write_metadata_us,
    b.ProfileEvents['BackupReadRemoteBytesToCalculateChecksums'] AS checksum_remote_read_bytes,
    b.ProfileEvents['ReadBufferFromS3Bytes'] AS s3_read_bytes,
    b.ProfileEvents['WriteBufferFromS3Bytes'] AS s3_written_bytes,
    b.ProfileEvents['S3CopyObject'] + b.ProfileEvents['S3UploadPartCopy'] AS s3_native_copies
FROM system.backups AS b
ORDER BY start_time DESC
LIMIT 1000
