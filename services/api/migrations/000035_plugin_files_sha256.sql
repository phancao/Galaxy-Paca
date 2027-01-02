-- 000035_plugin_files_sha256.sql (SPA-19043)
-- The SHA-256 of every file of an installed plugin, by path, recorded when it is
-- installed. A plugin is loaded only with exactly these files; {} means none
-- are on record. Only adds a column, so the previous version still runs on it.

ALTER TABLE plugins ADD COLUMN IF NOT EXISTS files_sha256 JSONB NOT NULL DEFAULT '{}'::jsonb;
