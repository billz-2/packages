-- Rendered from pkg/outbox by `go run ./scripts/genmigrations`: edit the template, not this file.
-- Refuses while a row exists: outbox rows are events not sent yet, failed rows are events set aside, and
-- dropping the tables would lose them; let a relay send them, and deal with the failed rows, first. A refused
-- down leaves both tables intact and the migration dirty at the version before: `migrate force` restores it.
-- The checks run through EXECUTE, so that a missing table passes.
DO $$
DECLARE
    pending BOOLEAN;
BEGIN
    IF to_regclass('"outbox"') IS NOT NULL THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM "outbox")' INTO pending;
        IF pending THEN
            RAISE EXCEPTION 'outbox still has rows: they would be lost';
        END IF;
    END IF;
    IF to_regclass('"outbox_failed"') IS NOT NULL THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM "outbox_failed")' INTO pending;
        IF pending THEN
            RAISE EXCEPTION 'outbox_failed still has rows: they would be lost';
        END IF;
    END IF;
END $$;

DROP TABLE IF EXISTS "outbox_failed";
DROP TABLE IF EXISTS "outbox";
