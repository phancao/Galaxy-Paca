-- Down for SPA-14150: 900000_tenant_rls.sql + 000034_tenant_marker.sql.
--
-- NOT embedded (the runner reads only *.sql at the migrations root) and never
-- run automatically. Order matters, because every boot re-applies every
-- migration file:
--   1. deploy an API image WITHOUT 000034/900000 (the commit before SPA-14150);
--   2. then run this file as the database owner, once per tenant database:
--        psql "$OWNER_DSN" -v ON_ERROR_STOP=1 -f 900000_tenant_rls.down.sql
-- Run it while the new image is still deployed and the next boot simply puts
-- everything back.
--
-- Drops only what SPA-14150 added: the policy, the RLS flags, the CHECK, the
-- tenant_id column (its value is derived — this database's tenant — and is
-- rebuilt from the marker if the change is re-applied), the helper function
-- and the marker. No application row is deleted.

BEGIN;

DO $down$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT c.oid, c.relname
          FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relname <> '__tenant'
         ORDER BY c.relname
    LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON public.%I', r.relname);
        EXECUTE format('ALTER TABLE public.%I NO FORCE ROW LEVEL SECURITY', r.relname);
        IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polrelid = r.oid) THEN
            EXECUTE format('ALTER TABLE public.%I DISABLE ROW LEVEL SECURITY', r.relname);
        END IF;
        EXECUTE format('ALTER TABLE public.%I DROP CONSTRAINT IF EXISTS %I',
                       r.relname, left(r.relname || '_tenant_is_this_db', 63));
        EXECUTE format('ALTER TABLE public.%I DROP COLUMN IF EXISTS tenant_id', r.relname);
    END LOOP;
END
$down$;

DROP FUNCTION IF EXISTS public.paca_db_tenant();
DROP TABLE IF EXISTS public.__tenant;

COMMIT;
