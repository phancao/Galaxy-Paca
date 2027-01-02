-- 000038_user_password_version.sql
-- Counts how often an account's password was replaced or dropped (SPA-19262). A
-- session begun with a password carries the number and ends when it changes.
--
-- The trigger counts, so every statement that writes a password does, and in
-- its own transaction.

BEGIN;

ALTER TABLE users ADD COLUMN IF NOT EXISTS password_version BIGINT NOT NULL DEFAULT 0;

CREATE OR REPLACE FUNCTION count_password_version()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.password_version := OLD.password_version + 1;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER trg_users_password_version
    BEFORE UPDATE ON users
    FOR EACH ROW
    WHEN (OLD.password_hash IS DISTINCT FROM NEW.password_hash)
    EXECUTE FUNCTION count_password_version();

COMMIT;
