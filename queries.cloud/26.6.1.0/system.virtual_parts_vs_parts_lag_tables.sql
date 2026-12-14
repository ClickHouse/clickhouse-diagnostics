-- tier: essential
-- needs: lag_scope
-- What each replica KNOWS about the chosen tables' parts (system.virtual_parts:
-- its view, refreshed from Keeper or the parts-update leader) against what it
-- has LOADED (active system.parts), per host × table × partition. A replica
-- with known_not_loaded > 0 knows of parts it has not fetched yet (a fetch
-- problem); one whose known_max_block trails its siblings' does not know of
-- them yet (a discovery problem). Only part_type 'Current' entries are
-- parts; the others are pending operations. virtual_parts has no block
-- columns: the part name is <partition_id>_<min>_<max>_<level>[_<mutation>],
-- so the max block is the second field after the partition prefix.
-- Approximate while a merge lands: a loaded merged part can cover virtual
-- parts not yet refreshed. Measured on 26.6: reading virtual_parts sends no
-- Keeper request. Tables: the lag scope only (≤ 20).
SELECT
    hostname,
    database,
    table,
    partition_id,
    countIf(known)                     AS known_parts,
    countIf(loaded)                    AS loaded_parts,
    countIf(known AND NOT loaded)      AS known_not_loaded,
    maxIf(max_block, known)            AS known_max_block,
    maxIf(max_block, loaded)           AS loaded_max_block
FROM
(
    SELECT
        hostname, database, table, partition_id, part_name,
        max(src = 'virtual')           AS known,
        max(src = 'loaded')            AS loaded,
        max(max_block)                 AS max_block
    FROM
    (
        SELECT hostName() AS hostname, database, table, partition_id, part_name, 'virtual' AS src,
               toInt64OrZero(splitByChar('_', substring(part_name, length(partition_id) + 2))[2]) AS max_block
        FROM clusterAllReplicas(default, system.virtual_parts)
        WHERE part_type = 'Current' AND {lag_scope}
        UNION ALL
        SELECT hostName() AS hostname, database, table, partition_id, name AS part_name, 'loaded' AS src,
               max_block_number AS max_block
        FROM clusterAllReplicas(default, system.parts)
        WHERE active AND {lag_scope}
    )
    GROUP BY hostname, database, table, partition_id, part_name
)
GROUP BY hostname, database, table, partition_id
ORDER BY known_not_loaded DESC, hostname, database, table, partition_id
LIMIT 20000
