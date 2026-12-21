-- Reverse script for migration 0020_notification_delivery.sql.
--
-- DISPOSABLE SCRATCH DATABASES ONLY. Migrations are forward-only:
-- packages/db-schema/migrate.sh has no down step and applies every *.sql
-- file under packages/db-schema/migrations/, so this file must NEVER be
-- placed there. It is kept only here (an integration-test fixture, NS-67)
-- and in docs/architecture/Task_20_Decision_Addendum.md. A rollback
-- procedure for any shared environment is part of a future deployment
-- approval, not of Task 20.
--
-- It drops the three new tables and their function, the two added UNIQUE
-- constraints, the webhook-secret CHECK, the nine added columns and the
-- relay role. DATA LOSS: delivery history, channel secrets, verification
-- state and quarantine evidence are destroyed. The role is cluster-wide:
-- DROP ROLE fails (and the whole script rolls back) while the role still
-- holds privileges in any other database.

BEGIN;

DROP TABLE IF EXISTS notification_outbox;
DROP TABLE IF EXISTS notification_dispatches;
DROP TABLE IF EXISTS notification_quarantine;
DROP FUNCTION IF EXISTS notification_quarantine_immutable();

ALTER TABLE alerts DROP CONSTRAINT IF EXISTS alerts_tenant_id_id_key;

ALTER TABLE notification_channels
    DROP CONSTRAINT IF EXISTS notification_channels_webhook_secret_check,
    DROP CONSTRAINT IF EXISTS notification_channels_tenant_id_id_key,
    DROP COLUMN IF EXISTS created_at,
    DROP COLUMN IF EXISTS verified_at,
    DROP COLUMN IF EXISTS disabled_at,
    DROP COLUMN IF EXISTS secret_ciphertext,
    DROP COLUMN IF EXISTS secret_key_id,
    DROP COLUMN IF EXISTS verification_code_hash,
    DROP COLUMN IF EXISTS verification_expires_at,
    DROP COLUMN IF EXISTS verification_attempts,
    DROP COLUMN IF EXISTS last_code_sent_at;

DROP ROLE IF EXISTS fddp_notification_relay;

COMMIT;
