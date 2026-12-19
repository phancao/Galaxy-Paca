-- SPA-14150 (SPA-9345, ADR-051 D2): every Paca database declares which tenant
-- it belongs to.
--
-- Paca keeps one database per tenant. Until now the tenant existed only as a
-- connection choice — nothing in the database said whose it was — so a DSN
-- pointed at the wrong database would have been served without complaint.
--
-- `__tenant` holds exactly one row: the tenant key of this database. The
-- migration runner binds app.tenant_id (SET LOCAL) to the tenant the
-- configuration says this DSN serves (database.TenantKey: the tenant code, or
-- "_" for the single nameless tenant of a deployment without SSO), and:
--   - a database with no marker yet is stamped with it;
--   - a database whose marker names ANOTHER tenant aborts the migration, so
--     the API refuses to start rather than serve tenant A from B's database.
-- A run with no tenant bound (psql by hand without PGOPTIONS) cannot stamp
-- and aborts too: guessing is exactly the fault ADR-051 forbids.
--
-- paca_db_tenant() is the DEFAULT of every tenant_id column (900000).
-- Re-run safe: every boot runs every file.

CREATE TABLE IF NOT EXISTS public.__tenant (
    singleton  boolean     PRIMARY KEY DEFAULT true CHECK (singleton),
    tenant     text        NOT NULL CHECK (tenant <> ''),
    stamped_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE public.__tenant IS
    'ADR-051 D2: the one tenant this database belongs to. Never edit by hand: a mismatch stops the API at boot (SPA-14150).';

DO $marker$
DECLARE
    want text := nullif(current_setting('app.tenant_id', true), '');
    have text;
BEGIN
    SELECT tenant INTO have FROM public.__tenant;
    IF have IS NULL THEN
        IF want IS NULL THEN
            RAISE EXCEPTION 'paca: this database has no __tenant marker and the migration run names no tenant (set app.tenant_id); refusing to guess (ADR-051, SPA-14150)';
        END IF;
        INSERT INTO public.__tenant (tenant) VALUES (want);
        RAISE NOTICE 'paca: database stamped as tenant % (SPA-14150)', want;
    ELSIF want IS NOT NULL AND want <> have THEN
        RAISE EXCEPTION 'paca: this database belongs to tenant %, but the configuration points tenant % at it; refusing to start (ADR-051 D2, SPA-14150)', have, want;
    END IF;
END
$marker$;

-- STABLE, not IMMUTABLE: it reads a table. SECURITY DEFINER so the app role,
-- which is given no privilege on __tenant, can still fill its own DEFAULT.
CREATE OR REPLACE FUNCTION public.paca_db_tenant() RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path = pg_catalog, public
AS $fn$ SELECT tenant FROM public.__tenant $fn$;
