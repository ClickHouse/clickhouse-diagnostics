-- needs: lag_scope
-- message_format_string is 23.1+; no root file (floor 22.8).
-- Log messages of the chosen tables by template, per host, hour, level and
-- logger class, Debug and above: which step of part discovery, fetching or
-- Keeper access the table's own loggers report, and how often. One example
-- line per group. message_format_string groups messages that differ only in
-- their values. The logger-name prefilter (a startsWith per chosen table, on
-- the LowCardinality logger_name) runs before the per-row extraction.
-- Window: 6 h by default. Rows capped at 20 000.
-- Table loggers are named backQuoteIfNeed(db).backQuoteIfNeed(table), so
-- either part may be backquoted (the same parsing as the lag signal).
WITH extractGroups(logger_name, '^(?:`((?:[^`\\\\]|\\\\.)*)`|([^.\\s`]+))\\.(?:`((?:[^`\\\\]|\\\\.)*)`|([^\\s`]+)) ') AS lg
SELECT
    toStartOfHour(event_time)                                                  AS time,
    hostName()                                                                 AS hostname,
    replaceRegexpAll(concat(lg[1], lg[2]), '\\\\(.)', '\\1')                 AS database,
    replaceRegexpAll(concat(lg[3], lg[4]), '\\\\(.)', '\\1')                 AS table,
    multiIf(match(logger_name, '\\)\\(([A-Za-z]+)\\)$'), extract(logger_name, '\\)\\(([A-Za-z]+)\\)$'),
            match(logger_name, ' \\(([A-Za-z]+)\\)$'),   extract(logger_name, ' \\(([A-Za-z]+)\\)$'),
            '')                                                                AS logger_class,
    level,
    message_format_string,
    count()                                                                    AS count,
    anyLast(leftUTF8(message, 300))                                            AS example
FROM system.text_log
WHERE event_date >= toDate({from:6h}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:6h} AND event_time <= {to:now}
  AND level IN ('Fatal', 'Critical', 'Error', 'Warning', 'Notice', 'Information', 'Debug')
  AND {lag_scope_loggers}
  AND {lag_scope}
GROUP BY time, hostname, database, table, logger_class, level, message_format_string
ORDER BY time, count DESC
LIMIT 20000
