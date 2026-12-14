-- needs: lag_scope
-- Keeper requests under the chosen tables' Keeper paths, per host, table,
-- 5 minutes, ClickHouse component and operation (26.3+:
-- aggregated_zookeeper_log with component and is_subrequest). Answers "did
-- this table's Keeper reads or notifications stall on one replica".
-- Paths come from system.replicas.zookeeper_path on every replica (a
-- static column — no Keeper read; shards have their own paths); a row is kept when its
-- parent_path is the table path or below it (compared with a trailing '/',
-- so /t does not match /t2). ops = standalone requests, in_multi = inside
-- Multi; latency weighted, standalone only; failed = non-ZOK answers.
-- Window: 6 h by default. Rows capped at 200 000.
WITH
(
    SELECT groupUniqArray((concat(database, '.', table), zookeeper_path))
    FROM clusterAllReplicas(default, system.replicas)
    WHERE {lag_scope}
) AS paths
SELECT
    toStartOfFiveMinutes(event_time)                                                AS time,
    hostname,
    tupleElement(arrayFirst(p -> startsWith(concat(parent_path, '/'), concat(p.2, '/')), paths), 1) AS table_name,
    component,
    operation,
    sumIf(count, is_subrequest = 0)                                                 AS ops,
    sumIf(count, is_subrequest = 1)                                                 AS in_multi,
    round(sumIf(average_latency * count, is_subrequest = 0) / nullIf(ops, 0))       AS avg_latency_us,
    maxIf(average_latency, is_subrequest = 0)                                       AS worst_group_latency_us,
    sum(arraySum(mapValues(mapFilter((code, n) -> code != 'ZOK', errors))))         AS failed
FROM clusterAllReplicas(default, system.aggregated_zookeeper_log)
WHERE event_date >= toDate({from:6h}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:6h} AND event_time <= {to:now}
  AND arrayExists(p -> startsWith(concat(parent_path, '/'), concat(p.2, '/')), paths)
GROUP BY time, hostname, table_name, component, operation
ORDER BY time, hostname, table_name, ops + in_multi DESC
LIMIT 200000
