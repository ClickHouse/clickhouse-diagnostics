-- tier: essential
-- needs: keeper
-- needs: lag_scope
-- Outdated and condemned parts of the chosen tables, per host (26.6+).
-- MUST stay scoped: measured on 26.6, system.shared_merge_tree_outdated_parts
-- sends about one Keeper List per SharedMergeTree table it visits (~724 per
-- run for 1 086 tables; ~1 with a one-table filter) — unfiltered on a
-- 27 000-table, 30-replica cluster that is ~800 000 Keeper requests.
-- shared_merge_tree_condemned_parts sent none.
SELECT
    hostname,
    database,
    table,
    sumIf(n, kind = 'outdated')                        AS outdated_parts,
    toString(minIf(since, kind = 'outdated'))          AS oldest_outdated_since,
    maxIf(n, kind = 'condemned')                       AS condemned_parts,
    toString(minIf(since, kind = 'condemned'))         AS oldest_condemned_since
FROM
(
    SELECT hostName() AS hostname, database, table, 'outdated' AS kind, count() AS n, min(outdated_since) AS since
    FROM clusterAllReplicas(default, system.shared_merge_tree_outdated_parts)
    WHERE {lag_scope}
    GROUP BY hostname, database, table
    UNION ALL
    SELECT hostName() AS hostname, database, table, 'condemned' AS kind, any(total_condemned_parts) AS n, min(condemned_since) AS since
    FROM clusterAllReplicas(default, system.shared_merge_tree_condemned_parts)
    WHERE {lag_scope}
    GROUP BY hostname, database, table
)
GROUP BY hostname, database, table
ORDER BY outdated_parts DESC, hostname, database, table
