-- 000036_user_deactivation_reason.sql
-- Why an account is closed (SPA-18987). deleted_at alone cannot tell an account
-- closed because Identity no longer lists the person here from one a Paca admin
-- closed by hand, and only the first may be reopened when the person returns.
--
--   'identity'  closed on Identity's word; reopened on Identity's word
--   'admin'     closed by a person; only a person reopens it
--   NULL        open, or closed before this column existed: reason unknown, so
--               never reopened automatically
--
-- Re-runs on every boot, so it must stay idempotent and must not fill in NULLs.

BEGIN;

ALTER TABLE users ADD COLUMN IF NOT EXISTS deactivation_reason TEXT;

COMMIT;
