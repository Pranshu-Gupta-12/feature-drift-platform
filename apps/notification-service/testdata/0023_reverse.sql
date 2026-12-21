-- 0023_reverse.sql — TEST FIXTURE ONLY (Task 21, SP-32). Never place this
-- file under packages/db-schema/migrations/: migrate.sh would apply it.
--
-- Restores the exact pre-0023 catalog on a DISPOSABLE database. Refuses,
-- with no change, while any slack or pagerduty dispatch exists (their rows
-- would violate the restored constraint). Removes the 0023 bookkeeping row
-- when migrate.sh recorded one.

BEGIN;

DO $$
DECLARE
    cname text;
BEGIN
    IF EXISTS (SELECT 1 FROM notification_dispatches WHERE channel_type IN ('slack', 'pagerduty')) THEN
        RAISE EXCEPTION '0023 reverse: slack or pagerduty dispatches exist; refusing';
    END IF;
    SELECT conname INTO cname
      FROM pg_constraint
     WHERE conrelid = 'public.notification_dispatches'::regclass
       AND contype = 'c'
       AND pg_get_constraintdef(oid) LIKE '%channel_type%';
    IF cname IS NULL THEN
        RAISE EXCEPTION '0023 reverse: channel_type CHECK not found';
    END IF;
    EXECUTE format('ALTER TABLE notification_dispatches DROP CONSTRAINT %I', cname);
    EXECUTE format($f$ALTER TABLE notification_dispatches ADD CONSTRAINT %I CHECK (channel_type IN ('email', 'webhook'))$f$, cname);
    IF to_regclass('public.schema_migrations') IS NOT NULL THEN
        DELETE FROM schema_migrations WHERE version = '0023_notification_slack_pagerduty.sql';
    END IF;
END
$$;

ALTER TABLE notification_channels DROP CONSTRAINT notification_channels_provider_secret_check;

COMMIT;
