-- tier: essential
-- Version and uptime of every replica. system.version comes from the one
-- replica that answered; during a rolling upgrade the replicas run different
-- builds, and this is the only place that shows which ran which.
SELECT
    hostName()                    AS hostname,
    version()                     AS version,
    uptime()                      AS uptime_s,
    toString(now() - uptime())    AS started_at
FROM clusterAllReplicas(default, system.one)
ORDER BY hostname
