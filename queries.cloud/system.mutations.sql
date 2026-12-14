-- tier: essential
SELECT 
  database,
  table,
  mutation_id,
  command,
  create_time,
  parts_to_do_names,
  parts_to_do,
  is_done,
  latest_fail_reason,
  is_killed
FROM clusterAllReplicas(default, system.mutations)
