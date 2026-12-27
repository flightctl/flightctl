package migration_test

import (
	"compress/gzip"
	"context"
	"io"
	"os"
	"strings"

	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func loadRelease15(db *gorm.DB) {
	GinkgoHelper()
	file, err := os.Open("testdata/release-1.5.sql.gz")
	Expect(err).NotTo(HaveOccurred())
	defer file.Close()
	reader, err := gzip.NewReader(file)
	Expect(err).NotTo(HaveOccurred())
	dump, err := io.ReadAll(reader)
	Expect(err).NotTo(HaveOccurred())
	Expect(db.Exec(string(dump)).Error).To(Succeed())
}

func newInstallation(ctx context.Context, log *logrus.Logger) *gorm.DB {
	GinkgoHelper()
	cfg, dbName, installed, err := testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, installed, dbName)).To(Succeed()) })
	installed = installed.WithContext(ctx)
	Expect(migration.Run(ctx, installed, log, false, enrollmentSignerName)).To(Succeed())
	return installed
}

// schemaOf describes everything in the schema except the order of columns.
func schemaOf(db *gorm.DB) []string {
	GinkgoHelper()
	var schema []string
	Expect(db.Raw(`
		SELECT 'column ' || table_name || '.' || column_name || ' ' || udt_name || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
			FROM information_schema.columns WHERE table_schema = 'public'
		UNION ALL SELECT 'constraint ' || conrelid::regclass || '.' || conname || ' ' || pg_get_constraintdef(oid) || ' ' || convalidated
			FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		UNION ALL SELECT 'index ' || pg_get_indexdef(i.indexrelid) || ' ' || i.indisvalid
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relnamespace = 'public'::regnamespace
		UNION ALL SELECT 'trigger ' || pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
		UNION ALL SELECT 'function ' || pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang
			WHERE p.pronamespace = 'public'::regnamespace AND l.lanname = 'plpgsql'
		ORDER BY 1`).Scan(&schema).Error).To(Succeed())
	return schema
}

var _ = Describe("Upgrade from release-1.5", func() {
	var (
		log *logrus.Logger
		ctx context.Context
		db  *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, created, dbName)).To(Succeed()) })
		db = created.WithContext(ctx)
		loadRelease15(db)
	})

	queryStrings := func(db *gorm.DB, sql string, args ...any) []string {
		GinkgoHelper()
		var values []string
		Expect(db.Raw(sql, args...).Scan(&values).Error).To(Succeed(), sql)
		return values
	}
	tables := func(db *gorm.DB) []string {
		GinkgoHelper()
		return queryStrings(db, `SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1`)
	}
	columns := func(db *gorm.DB, table string) string {
		GinkgoHelper()
		return strings.Join(queryStrings(db, `SELECT column_name FROM information_schema.columns WHERE table_name = ? ORDER BY 1`, table), ", ")
	}
	It("When the migration runs it should change no existing value and give the schema of a new installation", func() {
		previous := map[string]string{}
		content := func(table string) []string {
			GinkgoHelper()
			return queryStrings(db, `SELECT row_to_json(r)::text FROM (SELECT `+previous[table]+` FROM `+table+`) r ORDER BY 1`)
		}
		before := map[string][]string{}
		for _, table := range tables(db) {
			previous[table] = columns(db, table)
			before[table] = content(table)
		}
		Expect(before["devices"]).NotTo(BeEmpty())

		for run := range 2 {
			Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
			for table, rows := range before {
				if table == "schema_migrations" {
					Expect(content(table)).To(ContainElements(rows))
					continue
				}
				Expect(content(table)).To(Equal(rows), "%s after run %d", table, run+1)
			}
		}

		Expect(schemaOf(db)).To(Equal(schemaOf(newInstallation(ctx, log))))
	})

	It("When the migration is a dry run it should leave the database unchanged", func() {
		before := schemaOf(db)
		Expect(migration.Run(ctx, db, log, true, enrollmentSignerName)).To(MatchError(migration.ErrDryRunComplete))
		Expect(schemaOf(db)).To(Equal(before))
	})
})
