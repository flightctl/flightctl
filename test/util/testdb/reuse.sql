-- Installed in every reusable test database by reuse.go, as the Postgres admin.
--
-- testdb.reset() returns the public schema's rows and sequences to their state in the template.
-- It returns NULL when the database can be handed to another spec, or the reason it cannot.
-- Call it with session_replication_role = replica, which skips triggers and foreign key checks:
-- the result is the template's own content. Set that once per connection, not in the function,
-- because every change of the setting discards the function's cached plans.
CREATE SCHEMA testdb;

-- Schema changes are not undone. Any DDL is recorded, and reset() then refuses the database.
CREATE TABLE testdb.schema_changes (command text);
-- The public schema's size when the clone was made. Indexes and TOAST are included, so reset()
-- can tell a large fixture from the template's own size.
CREATE TABLE testdb.baseline_size (public_bytes bigint NOT NULL);
CREATE FUNCTION testdb.record_schema_change() RETURNS event_trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
	INSERT INTO testdb.schema_changes VALUES (tg_tag);
END $$;

DO $install$
DECLARE
	tbl name;
	seq record;
	seeded boolean;
	body text := '';
	other text;
	baseline bigint;
BEGIN
	SELECT coalesce(sum(pg_total_relation_size(oid)), 0) INTO baseline FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind = 'r';
	INSERT INTO testdb.baseline_size VALUES (baseline);
	SELECT format('%I.%I', n.nspname, c.relname) INTO other
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'S') AND n.nspname NOT IN ('public', 'testdb', 'information_schema')
			AND n.nspname NOT LIKE 'pg\_%' LIMIT 1;
	IF FOUND THEN
		RAISE EXCEPTION 'testdb.reset() covers only the public schema, but migrations created %', other;
	END IF;
	FOR tbl IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename LOOP
		EXECUTE format('SELECT EXISTS (SELECT FROM public.%I)', tbl) INTO seeded;
		IF NOT seeded THEN
			body := body || format(
				'IF EXISTS (SELECT FROM public.%1$I) THEN DELETE FROM public.%1$I; END IF;', tbl);
			CONTINUE;
		END IF;
		-- Rows that migrations created: remove what a spec added or changed, then put back
		-- what it changed or removed.
		EXECUTE format('CREATE TABLE testdb.%I AS TABLE public.%I', 'seed_' || tbl, tbl);
		body := body || format($sql$
			DELETE FROM public.%1$I live_row WHERE NOT EXISTS (
				SELECT FROM testdb.%2$I seed_row WHERE seed_row::text = live_row::text);
			INSERT INTO public.%1$I SELECT seed_row.* FROM testdb.%2$I seed_row WHERE NOT EXISTS (
				SELECT FROM public.%1$I live_row WHERE live_row::text = seed_row::text);
			$sql$, tbl, 'seed_' || tbl);
	END LOOP;
	FOR seq IN SELECT * FROM pg_sequences WHERE schemaname = 'public' LOOP
		body := body || format('PERFORM setval(%L, %s, %L);', format('public.%I', seq.sequencename),
			coalesce(seq.last_value, seq.start_value), seq.last_value IS NOT NULL);
	END LOOP;

	-- DELETE instead of TRUNCATE: for the few rows a spec writes it is over ten times cheaper,
	-- because TRUNCATE creates new files for each table and all of its indexes. Deleted rows
	-- still take up space, so a database that has grown well past the template is not worth
	-- keeping. pg_total_relation_size includes indexes and TOAST, which a fixture can grow
	-- without changing the table's own pages.
	EXECUTE format($sql$
		CREATE FUNCTION testdb.reset(max_bytes bigint) RETURNS text LANGUAGE plpgsql AS $reset$
		DECLARE
			reason text;
		BEGIN
			SELECT 'schema change: ' || command INTO reason FROM testdb.schema_changes LIMIT 1;
			IF FOUND THEN
				RETURN reason;
			END IF;
			SELECT 'size: ' || sum(pg_total_relation_size(oid)) INTO reason FROM pg_class
				WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'
				HAVING sum(pg_total_relation_size(oid)) >
					(SELECT public_bytes FROM testdb.baseline_size) + max_bytes;
			IF FOUND THEN
				RETURN reason;
			END IF;
			%s
			RETURN NULL;
		END $reset$ $sql$, body);
END $install$;

CREATE EVENT TRIGGER testdb_schema_change ON ddl_command_end EXECUTE FUNCTION testdb.record_schema_change();
ALTER EVENT TRIGGER testdb_schema_change ENABLE ALWAYS;
