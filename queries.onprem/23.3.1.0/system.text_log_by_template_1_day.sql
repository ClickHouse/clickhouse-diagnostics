-- tier: essential
-- message_format_string is 23.1+; no root file (floor 22.8).
-- Warning-and-worse log volume per hour, host, level, logger class and
-- message template over the last day, with one example. text_log_histogram
-- groups by logger class only; the template says WHICH error, so e.g. a
-- Keeper "node doesn't exist" for dropped tables and a session expiry are
-- counted apart. At most 300 rows per hour, the largest groups first.
SELECT
    toStartOfHour(event_time)                                                  AS time,
    hostName()                                                                 AS hostname,
    level,
    multiIf(match(logger_name, '\\)\\(([A-Za-z]+)\\)$'),           extract(logger_name, '\\)\\(([A-Za-z]+)\\)$'),
            match(logger_name, '^[A-Za-z0-9_:/]+ ?\\(.*\\)$'),       extract(logger_name, '^([A-Za-z0-9_:/]+) ?\\('),
            match(logger_name, ' \\(([A-Za-z]+)\\)$'),              extract(logger_name, ' \\(([A-Za-z]+)\\)$'),
            logger_name)                                               AS logger_class,
    message_format_string,
    count()                                                                    AS count,
    anyLast(leftUTF8(message, 300))                                            AS example
FROM system.text_log
WHERE event_date >= toDate({from:1d}, timezone()) AND event_date <= toDate({to:now}, timezone())
  AND event_time > {from:1d} AND event_time <= {to:now}
  AND level IN ('Warning', 'Error', 'Critical', 'Fatal')
GROUP BY time, hostname, level, logger_class, message_format_string
ORDER BY time, count DESC
LIMIT 300 BY time
LIMIT 10000
