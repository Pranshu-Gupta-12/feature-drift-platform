-- 0023_notification_slack_pagerduty.sql
--
-- Task 21 (ADR-0011, approved scope proposal revision 3 §12):
-- Slack and PagerDuty notification channels. The approved proposal calls
-- this migration 0021 and the ADR ADR-0010; both numbers were taken by r7/r8
-- (0021 tenant consistency, ADR-0010 baseline stats worker), so they were
-- renumbered when Task 21 was ported onto r11 (owner decision 2026-12-11).
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT. Apply it ONLY to disposable
-- databases. It needs 0020 (approved for deployment, like 0018–0022; see the
-- db-schema README's "Deployment approval" table) and does not depend on
-- 0021 or 0022.
--
-- What it does (and nothing else: no table, column, role, grant or RLS
-- policy changes):
--   1. Widens the notification_dispatches channel_type CHECK from
--      ('email','webhook') to ('email','webhook','slack','pagerduty'). The
--      constraint to replace is found by CATALOG LOOKUP, never by an assumed
--      name, and its definition must equal the 0020 definition exactly.
--   2. Adds a NOT VALID CHECK on notification_channels requiring
--      secret_ciphertext and secret_key_id for slack and pagerduty channels.
--      NOT VALID: it applies to new and updated rows only; rows created
--      before 0023 (0009 already allowed these types) are kept and are never
--      sent to (router exclusion / secret_unavailable).
--
-- Fail closed: every entry check raises before any change, and everything
-- runs in one transaction. The reverse script is a test fixture
-- (apps/notification-service/testdata/0023_reverse.sql) and is never placed
-- in this directory.

BEGIN;

DO $$
DECLARE
    n     integer;
    cname text;
    cdef  text;
BEGIN
    IF to_regclass('public.notification_dispatches') IS NULL OR to_regclass('public.notification_channels') IS NULL THEN
        RAISE EXCEPTION '0023: the 0020 tables are missing; apply 0020 first';
    END IF;

    SELECT count(*) INTO n
      FROM pg_constraint
     WHERE conrelid = 'public.notification_dispatches'::regclass
       AND contype = 'c'
       AND pg_get_constraintdef(oid) LIKE '%channel_type%';
    IF n <> 1 THEN
        RAISE EXCEPTION '0023: expected exactly one channel_type CHECK on notification_dispatches, found %', n;
    END IF;

    SELECT conname, pg_get_constraintdef(oid) INTO cname, cdef
      FROM pg_constraint
     WHERE conrelid = 'public.notification_dispatches'::regclass
       AND contype = 'c'
       AND pg_get_constraintdef(oid) LIKE '%channel_type%';
    IF cdef <> 'CHECK ((channel_type = ANY (ARRAY[''email''::text, ''webhook''::text])))' THEN
        RAISE EXCEPTION '0023: the channel_type CHECK % has an unexpected definition; refusing to replace it', cname;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_constraint
                WHERE conrelid = 'public.notification_channels'::regclass
                  AND conname = 'notification_channels_provider_secret_check') THEN
        RAISE EXCEPTION '0023: notification_channels_provider_secret_check already exists';
    END IF;

    -- Same name as the replaced constraint, so the reverse script can
    -- restore the exact pre-0023 catalog.
    EXECUTE format('ALTER TABLE notification_dispatches DROP CONSTRAINT %I', cname);
    EXECUTE format($f$ALTER TABLE notification_dispatches ADD CONSTRAINT %I
                      CHECK (channel_type IN ('email', 'webhook', 'slack', 'pagerduty'))$f$, cname);
END
$$;

ALTER TABLE notification_channels
    ADD CONSTRAINT notification_channels_provider_secret_check
    CHECK ((type NOT IN ('slack', 'pagerduty')) OR (secret_ciphertext IS NOT NULL AND secret_key_id IS NOT NULL)) NOT VALID;

COMMIT;
