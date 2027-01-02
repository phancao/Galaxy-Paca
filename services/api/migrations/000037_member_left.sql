-- 000037_member_left.sql
-- When a person was given what they hold, so that tenant.member.left ends what
-- came before the moment they left and nothing given since (SPA-19181).
--
--   project_members.granted_at     membership restored, or its role set, last at
--   users.role_granted_at          global role set last at
--   users.sessions_revoked_before  sessions begun before this moment are over
--
-- NULL in the first two: nothing was given since the row was created, so
-- created_at is the time. NULL in the third: no session was ended this way.
--
-- Re-runs on every boot, so it must stay idempotent and must not fill in NULLs.

BEGIN;

ALTER TABLE project_members ADD COLUMN IF NOT EXISTS granted_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS role_granted_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS sessions_revoked_before TIMESTAMPTZ;

COMMIT;
