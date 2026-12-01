-- Rendered from pkg/inbox by `go run ./scripts/genmigrations`: edit the template, not this file.
-- Refuses while a queued or dead row exists: they are messages not handled yet, and dropping the table would
-- lose them. A refused down leaves the table intact and the migration dirty at the version before:
-- `migrate force` restores it. The check runs through EXECUTE, so that a missing table passes.
DO $$
DECLARE
    pending BOOLEAN;
BEGIN
    IF to_regclass('"processed_events"') IS NOT NULL THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM "processed_events" WHERE status <> 0)' INTO pending;
        IF pending THEN
            RAISE EXCEPTION 'processed_events still has queued or dead rows: they would be lost';
        END IF;
    END IF;
END $$;

DROP TABLE IF EXISTS "processed_events";
