package store_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// changeEveryTable inserts a row into each empty table, filling only the columns that need a
// value, and changes or removes the rows that migrations created. It also advances the sequences.
const changeEveryTable = `
DO $$
DECLARE
	tbl name;
	seq name;
	col record;
	seeded boolean;
	cols text[];
	vals text[];
	val text;
BEGIN
	SET LOCAL session_replication_role = replica;
	FOR tbl IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' LOOP
		EXECUTE format('SELECT EXISTS (SELECT FROM %I)', tbl) INTO seeded;
		IF tbl = 'organizations' THEN
			UPDATE organizations SET display_name = 'changed';
		ELSIF seeded THEN
			EXECUTE format('DELETE FROM %I', tbl);
		ELSE
			cols := '{}';
			vals := '{}';
			FOR col IN SELECT column_name, data_type FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = tbl AND ((is_nullable = 'NO' AND column_default IS NULL)
					OR (table_name = 'enrollment_approval_policies' AND column_name = 'spec'))
			LOOP
				val := CASE
					WHEN col.data_type IN ('text', 'character varying') THEN 'x'
					WHEN col.data_type IN ('smallint', 'integer', 'bigint', 'numeric', 'real', 'double precision') THEN '1'
					WHEN col.data_type IN ('date', 'timestamp without time zone', 'timestamp with time zone') THEN 'now'
					WHEN col.data_type = 'boolean' THEN 'true'
					WHEN col.data_type = 'uuid' THEN gen_random_uuid()::text
					WHEN col.data_type = 'bytea' THEN '\x00'
					WHEN col.data_type IN ('json', 'jsonb') THEN '{"certificateName": "x"}'
					WHEN col.data_type = 'ARRAY' THEN '{}'
				END;
				IF val IS NULL THEN
					RAISE EXCEPTION 'add a value for type % to changeEveryTable, for column %.%', col.data_type, tbl, col.column_name;
				END IF;
				cols := cols || quote_ident(col.column_name);
				vals := vals || quote_literal(val);
			END LOOP;
			IF cols = '{}' THEN
				EXECUTE format('INSERT INTO %I DEFAULT VALUES', tbl);
			ELSE
				EXECUTE format('INSERT INTO %I (%s) VALUES (%s)', tbl, array_to_string(cols, ','), array_to_string(vals, ','));
			END IF;
		END IF;
	END LOOP;
	FOR seq IN SELECT sequencename FROM pg_sequences WHERE schemaname = 'public' LOOP
		PERFORM nextval(quote_ident(seq));
	END LOOP;
END $$`

// databaseContent returns every row and sequence of the public schema, by table. It does not
// depend on how the database was reset, so it also notices tables that a reset would miss.
func databaseContent(ctx context.Context, db *gorm.DB) map[string]string {
	content := map[string]string{}
	var tables []string
	Expect(db.WithContext(ctx).Raw(`SELECT tablename FROM pg_tables WHERE schemaname = 'public'`).Scan(&tables).Error).To(Succeed())
	Expect(tables).To(ContainElements("devices", "organizations", "catalogs"))
	for _, table := range tables {
		var rows []string
		Expect(db.WithContext(ctx).Raw(fmt.Sprintf(`SELECT t::text FROM public.%q t ORDER BY 1`, table)).Scan(&rows).Error).To(Succeed())
		content[table] = strings.Join(rows, "\n")
	}
	var sequences []string
	Expect(db.WithContext(ctx).Raw(`SELECT sequencename || ' ' || coalesce(last_value::text, 'unused') FROM pg_sequences ORDER BY 1`).Scan(&sequences).Error).To(Succeed())
	content["sequences"] = strings.Join(sequences, "\n")
	return content
}

// postgresProxy forwards connections to a database server. After hold is set, new connections wait
// until release is called.
type postgresProxy struct {
	port uint
	// accepted counts the connections, including those that wait.
	accepted atomic.Int64
	hold     atomic.Bool
	// waiting receives a value when a connection starts to wait.
	waiting  chan struct{}
	released chan struct{}
	release  func()
}

func startPostgresProxy(cfg *config.Config) *postgresProxy {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(listener.Close)
	p := &postgresProxy{
		port:     uint(listener.Addr().(*net.TCPAddr).Port), //nolint:gosec // G115: a TCP port always fits.
		waiting:  make(chan struct{}, 1),
		released: make(chan struct{}),
	}
	p.release = sync.OnceFunc(func() { close(p.released) })
	DeferCleanup(p.release)
	server := net.JoinHostPort(cfg.Database.Hostname, fmt.Sprint(cfg.Database.Port))
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			p.accepted.Add(1)
			go p.forward(client, server)
		}
	}()
	return p
}

func (p *postgresProxy) forward(client net.Conn, server string) {
	defer client.Close()
	if p.hold.Load() {
		select {
		case p.waiting <- struct{}{}:
		default:
		}
		<-p.released
	}
	upstream, err := net.Dial("tcp", server)
	if err != nil {
		return
	}
	defer upstream.Close()
	go func() {
		_, _ = io.Copy(upstream, client)
		upstream.Close()
	}()
	_, _ = io.Copy(client, upstream)
}

var _ = Describe("Reused test databases", func() {
	var (
		ctx context.Context
		log *logrus.Logger
	)

	create := func(prefix string) (*config.Config, string, *gorm.DB) {
		GinkgoHelper()
		cfg, name, db, err := testdb.CreateTestDB(ctx, log, prefix, store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		return cfg, name, db
	}
	finish := func(cfg *config.Config, name string, db *gorm.DB) {
		GinkgoHelper()
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, name)).To(Succeed())
	}
	backend := func(db *gorm.DB) (pid int) {
		GinkgoHelper()
		Expect(db.WithContext(ctx).Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error).To(Succeed())
		return pid
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
	})

	It("When a spec wrote to every table it should give the next spec the template's content", func() {
		cfg, name, db := create("clone")
		want := databaseContent(ctx, db)
		finish(cfg, name, db)

		cfg, name, db = create("")
		Expect(databaseContent(ctx, db)).To(Equal(want))
		pid := backend(db)
		adminCfg := config.NewDefault()
		testdb.ApplyIntegrationConnectionOverrides(adminCfg)
		adminCfg.Database.Name = name
		adminCfg.Database.User = testdb.IntegrationPostgresAdminUser()
		adminCfg.Database.Password = testdb.IntegrationPostgresAdminPassword()
		admin, err := testdb.OpenMinimalAdminDB(adminCfg, log)
		Expect(err).NotTo(HaveOccurred())
		Expect(admin.Exec(changeEveryTable).Error).To(Succeed())
		testdb.CloseDB(admin)
		dirty := databaseContent(ctx, db)
		for table, rows := range want {
			Expect(dirty[table]).NotTo(Equal(rows), "%s must differ for this test to be useful", table)
		}
		finish(cfg, name, db)

		cfg, reused, db := create("")
		Expect(reused).To(Equal(name))
		Expect(backend(db)).To(Equal(pid), "the connection should be kept")
		Expect(databaseContent(ctx, db)).To(Equal(want))
		finish(cfg, reused, db)
	})

	It("When a spec changed its session it should give the next spec a new session state", func() {
		cfg, name, db := create("")
		sqlDB, err := db.DB()
		Expect(err).NotTo(HaveOccurred())
		sqlDB.SetMaxOpenConns(1)
		pid := backend(db)
		for _, statement := range []string{
			`SET work_mem = '123MB'`, `PREPARE leftover AS SELECT 1`, `SELECT pg_advisory_lock(42)`, `LISTEN leftover`,
		} {
			Expect(db.WithContext(ctx).Exec(statement).Error).To(Succeed())
		}
		finish(cfg, name, db)

		cfg, reused, db := create("")
		Expect(reused).To(Equal(name))
		Expect(backend(db)).To(Equal(pid))
		var state struct {
			WorkMem                     string
			Prepared, Locks, Subscribed int
		}
		Expect(db.WithContext(ctx).Raw(`SELECT current_setting('work_mem') AS work_mem,
			(SELECT count(*) FROM pg_prepared_statements WHERE name = 'leftover') AS prepared,
			(SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()) AS locks,
			(SELECT count(*) FROM pg_listening_channels()) AS subscribed`).Scan(&state).Error).To(Succeed())
		Expect(state.WorkMem).NotTo(Equal("123MB"))
		Expect([]int{state.Prepared, state.Locks, state.Subscribed}).To(Equal([]int{0, 0, 0}))
		finish(cfg, reused, db)
	})

	It("When a later spec uses another database user it should not reuse that user's connection", func() {
		asAdmin := func(cfg *config.Config, log *logrus.Logger, opts ...store.InitOption) (*gorm.DB, error) {
			cfg.Database.User = testdb.IntegrationPostgresAdminUser()
			cfg.Database.Password = testdb.IntegrationPostgresAdminPassword()
			return store.InitDB(cfg, log, opts...)
		}
		cfg, name, first, err := testdb.CreateTestDB(ctx, log, "", asAdmin)
		Expect(err).NotTo(HaveOccurred())
		var user string
		Expect(first.WithContext(ctx).Raw(`SELECT current_user`).Scan(&user).Error).To(Succeed())
		Expect(user).To(Equal(testdb.IntegrationPostgresAdminUser()))
		adminPID := backend(first)
		finish(cfg, name, first)

		cfg, reused, second := create("")
		Expect(reused).To(Equal(name))
		Expect(second.WithContext(ctx).Raw(`SELECT current_user`).Scan(&user).Error).To(Succeed())
		Expect(user).To(Equal(cfg.Database.User))
		Expect(user).NotTo(Equal(testdb.IntegrationPostgresAdminUser()))
		Expect(backend(second)).NotTo(Equal(adminPID))
		finish(cfg, reused, second)
	})

	It("When the caller's context is cancelled it should still drop the database", func() {
		cfg, name, db := create("")
		Expect(db.WithContext(ctx).Exec(`CREATE TEMP TABLE leftover (id int)`).Error).To(Succeed())
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		Expect(testdb.DeleteTestDB(cancelled, log, cfg, db, name)).NotTo(Succeed())

		adminCfg := config.NewDefault()
		adminCfg.Alertmanager = nil
		testdb.ApplyIntegrationConnectionOverrides(adminCfg)
		adminCfg.Database.Name = "postgres"
		adminCfg.Database.User = testdb.IntegrationPostgresAdminUser()
		adminCfg.Database.Password = testdb.IntegrationPostgresAdminPassword()
		admin, err := testdb.OpenMinimalAdminDB(adminCfg, log)
		Expect(err).NotTo(HaveOccurred())
		defer testdb.CloseDB(admin)
		var exists bool
		Expect(admin.Raw(`SELECT EXISTS (SELECT FROM pg_database WHERE datname = ?)`, name).Scan(&exists).Error).To(Succeed())
		Expect(exists).To(BeFalse())
	})

	It("When a spec registered a callback or kept its handle neither should affect the next spec", func() {
		cfg, name, first := create("")
		called := false
		Expect(first.Callback().Query().Before("gorm:query").Register("test:leftover", func(*gorm.DB) { called = true })).To(Succeed())
		finish(cfg, name, first)

		cfg, reused, second := create("")
		Expect(reused).To(Equal(name))
		var organizations int64
		Expect(second.WithContext(ctx).Table("organizations").Count(&organizations).Error).To(Succeed())
		Expect(called).To(BeFalse())
		Expect(first.WithContext(ctx).Exec(`DELETE FROM organizations`).Error).To(MatchError(ContainSubstring("closed")))
		finish(cfg, reused, second)
	})

	It("When a spec is still connecting as it ends the connection should not reach the next spec's data", func() {
		var proxy *postgresProxy
		throughProxy := func(cfg *config.Config, log *logrus.Logger, opts ...store.InitOption) (*gorm.DB, error) {
			proxy = startPostgresProxy(cfg)
			proxied, database := *cfg, *cfg.Database
			database.Hostname, database.Port = "127.0.0.1", proxy.port
			proxied.Database = &database
			return store.InitDB(&proxied, log, opts...)
		}
		cfg, name, first, err := testdb.CreateTestDB(ctx, log, "", throughProxy)
		Expect(err).NotTo(HaveOccurred())

		// The database may come with connections that earlier specs opened. Use them all, until one
		// goes through the proxy, so that the query has to open another.
		var busy []*gorm.DB
		for len(busy) == 0 || proxy.accepted.Load() == 0 {
			tx := first.WithContext(ctx).Begin()
			Expect(tx.Error).NotTo(HaveOccurred())
			busy = append(busy, tx)
		}
		proxy.hold.Store(true)
		late := make(chan error, 1)
		go func() { late <- first.WithContext(ctx).Exec(`UPDATE organizations SET display_name = 'late'`).Error }()
		Eventually(proxy.waiting).WithTimeout(10 * time.Second).Should(Receive())
		for _, tx := range busy {
			Expect(tx.Rollback().Error).To(Succeed())
		}
		finish(cfg, name, first)

		cfg, reused, second := create("")
		Expect(reused).To(Equal(name))
		proxy.release()
		var lateErr error
		Eventually(late).WithTimeout(10 * time.Second).Should(Receive(&lateErr))
		Expect(lateErr).To(MatchError(ContainSubstring("returned with DeleteTestDB")))
		var changed int64
		Expect(second.WithContext(ctx).Table("organizations").Where("display_name = 'late'").Count(&changed).Error).To(Succeed())
		Expect(changed).To(BeZero())
		// The kept connection ends with the proxy, so have the database replaced.
		Expect(second.WithContext(ctx).Exec(`CREATE TEMP TABLE leftover (id int)`).Error).To(Succeed())
		finish(cfg, reused, second)
	})

	DescribeTable("should not reuse a database",
		func(leave func(name string, db *gorm.DB) (cleanup func())) {
			cfg, name, db := create("")
			cleanup := leave(name, db)
			finish(cfg, name, db)
			cleanup()

			cfg, next, db := create("")
			Expect(next).NotTo(Equal(name))
			var exists bool
			Expect(db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT FROM pg_database WHERE datname = ?)`, name).Scan(&exists).Error).To(Succeed())
			Expect(exists).To(BeFalse(), "the database should be dropped")
			finish(cfg, next, db)
		},
		Entry("when the spec changed the schema", func(_ string, db *gorm.DB) func() {
			Expect(db.WithContext(ctx).Exec(`CREATE TEMP TABLE leftover (id int)`).Error).To(Succeed())
			return func() {}
		}),
		Entry("when the spec left a transaction open", func(_ string, db *gorm.DB) func() {
			tx := db.WithContext(ctx).Begin()
			Expect(tx.Exec(`DELETE FROM catalogs`).Error).To(Succeed())
			// The dropped database has already ended the transaction, so the result is irrelevant.
			return func() { _ = tx.Rollback() }
		}),
		Entry("when the spec wrote a lot of data", func(_ string, db *gorm.DB) func() {
			Expect(db.WithContext(ctx).Exec(`INSERT INTO organizations (id, external_id, display_name)
				SELECT gen_random_uuid(), g::text, repeat(md5(g::text), 60) FROM generate_series(1, 6000) g`).Error).To(Succeed())
			return func() {}
		}),
		Entry("when the spec wrote a large toasted value", func(_ string, db *gorm.DB) func() {
			Expect(db.WithContext(ctx).Exec(`INSERT INTO events (org_id, name, message)
				SELECT id, 'large-toast', (SELECT string_agg(md5(g::text), '') FROM generate_series(1, 2000000) g)
				FROM organizations LIMIT 1`).Error).To(Succeed())
			return func() {}
		}),
	)
})
