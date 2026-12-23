-- SPA-14150 (SPA-9345, ADR-036 T1/T4, ADR-051): tenant_id + FORCE row-level
-- security on every Paca table, as a second layer behind the per-tenant
-- database.
--
-- Numbered 900000 on purpose: the runner applies files in lexicographic order
-- on EVERY boot, so this sweep always runs last and covers every table in
-- `public` — including ones a later migration (000035…) adds. A new table
-- needs nothing of its own; the next boot puts it under the same rule.
--
-- For each table in public (except the __tenant marker itself):
--   T1  tenant_id text NOT NULL DEFAULT paca_db_tenant()
--       Existing rows are stamped with THIS database's tenant (000034's
--       marker): one database, one known tenant. Rows that already name a
--       different tenant are never reassigned — the migration aborts and says
--       how many, so a person decides (SPA-9341: "không tự gán tenant").
--   D3  CHECK (tenant_id = '<this database>'): Postgres itself refuses a row
--       of another tenant, whoever writes it.
--   T4  ENABLE + FORCE RLS, policy tenant_isolation, closed by default:
--       USING = WITH CHECK = tenant_id = current_setting('app.tenant_id', true)
--       With app.tenant_id unset the setting is NULL and nothing matches: a
--       session that was never bound reads no row and writes none.
--       The app binds app.tenant_id per statement from the request's tenant
--       (internal/platform/database/tenant.go).
--
-- Superusers bypass RLS whatever FORCE says; the request path runs as the
-- non-superuser DB_APP_ROLE (SPA-9343), which does not.
-- Re-run safe: every step checks the catalog first; nothing is added twice,
-- no column is ever re-added or dropped (attnums stay put).
-- Down: migrations/down/900000_tenant_rls.down.sql.

DO $rls$
DECLARE
    me        text;
    r         record;
    col_type  text;
    not_null  boolean;
    has_def   boolean;
    n_null    bigint;
    n_foreign bigint;
    pred      constant text := '(tenant_id = current_setting(''app.tenant_id'', true))';
BEGIN
    SELECT tenant INTO me FROM public.__tenant;
    IF me IS NULL THEN
        RAISE EXCEPTION 'paca: no __tenant marker; 000034 must run first (SPA-14150)';
    END IF;

    FOR r IN
        SELECT c.oid, c.relname, c.relrowsecurity, c.relforcerowsecurity
          FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND c.relname <> '__tenant'
           AND NOT c.relispartition
         ORDER BY c.relname
    LOOP
        -- T1: the column.
        SELECT format_type(a.atttypid, a.atttypmod), a.attnotnull, a.atthasdef
          INTO col_type, not_null, has_def
          FROM pg_attribute a
         WHERE a.attrelid = r.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped;
        IF NOT FOUND THEN
            EXECUTE format('ALTER TABLE public.%I ADD COLUMN tenant_id text', r.relname);
            col_type := 'text'; not_null := false; has_def := false;
        END IF;
        IF col_type <> 'text' THEN
            RAISE EXCEPTION 'paca: public.%.tenant_id is %, expected text (SPA-14150)', r.relname, col_type;
        END IF;

        IF NOT not_null THEN
            -- Count before stamping (SPA-9341): rows with no tenant get this
            -- database's; rows naming another tenant stop the boot.
            EXECUTE format(
                'SELECT count(*) FILTER (WHERE tenant_id IS NULL),
                        count(*) FILTER (WHERE tenant_id IS NOT NULL AND tenant_id <> %L)
                   FROM public.%I', me, r.relname)
               INTO n_null, n_foreign;
            IF n_foreign > 0 THEN
                RAISE EXCEPTION 'paca: public.% has % rows naming a tenant other than this database''s (%); not reassigning them (SPA-14150)',
                    r.relname, n_foreign, me;
            END IF;
            IF n_null > 0 THEN
                EXECUTE format('UPDATE public.%I SET tenant_id = %L WHERE tenant_id IS NULL', r.relname, me);
                RAISE NOTICE 'paca: public.%: % rows stamped with tenant % (SPA-14150)', r.relname, n_null, me;
            END IF;
            EXECUTE format('ALTER TABLE public.%I ALTER COLUMN tenant_id SET NOT NULL', r.relname);
        END IF;
        IF NOT has_def THEN
            EXECUTE format('ALTER TABLE public.%I ALTER COLUMN tenant_id SET DEFAULT public.paca_db_tenant()', r.relname);
        END IF;

        -- D3: the database pins its own tenant.
        IF NOT EXISTS (SELECT 1 FROM pg_constraint
                        WHERE conrelid = r.oid AND conname = left(r.relname || '_tenant_is_this_db', 63)) THEN
            EXECUTE format('ALTER TABLE public.%I ADD CONSTRAINT %I CHECK (tenant_id = %L)',
                           r.relname, left(r.relname || '_tenant_is_this_db', 63), me);
        END IF;

        -- T4: FORCE RLS, closed policy.
        IF NOT r.relrowsecurity THEN
            EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', r.relname);
        END IF;
        IF NOT r.relforcerowsecurity THEN
            EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', r.relname);
        END IF;
        IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polrelid = r.oid AND polname = 'tenant_isolation') THEN
            EXECUTE format('CREATE POLICY tenant_isolation ON public.%I USING %s WITH CHECK %s',
                           r.relname, pred, pred);
        END IF;
    END LOOP;
END
$rls$;
