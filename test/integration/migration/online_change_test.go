package migration_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/schema"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var _ = Describe("Change of a table in use", func() {
	var (
		log    *logrus.Logger
		ctx    context.Context
		cfg    *config.Config
		db     *gorm.DB
		dbName string
		locks  schema.LockPolicy
	)

	const org = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	parentOfPart := schema.Reference{Table: "parts", Column: "machine_uid", NameColumn: "machine_name",
		Targets: []schema.Target{{Table: "machines", Name: schema.NameIn("machine_name")}}}

	exec := func(sql string, args ...any) {
		GinkgoHelper()
		Expect(db.Exec(sql, args...).Error).To(Succeed(), sql)
	}
	queryStrings := func(sql string, args ...any) []string {
		GinkgoHelper()
		var values []string
		Expect(db.Raw(sql, args...).Scan(&values).Error).To(Succeed(), sql)
		return values
	}
	count := func(rows string) int {
		GinkgoHelper()
		var number int
		Expect(db.Raw("SELECT count(*) FROM "+rows).Scan(&number).Error).To(Succeed(), rows)
		return number
	}
	online := func() *schema.Change { return schema.ChangeOnline(db, log, locks) }

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		locks = schema.LockPolicy{Timeout: 100 * time.Millisecond, MinPause: 10 * time.Millisecond, MaxPause: 20 * time.Millisecond, GiveUpAfter: 20 * time.Second}
		var err error
		cfg, dbName, db, err = testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		db = db.WithContext(ctx)
		exec(`
			CREATE TABLE machines (org_id uuid NOT NULL, name text NOT NULL, note text, PRIMARY KEY (org_id, name));
			CREATE TABLE parts (org_id uuid NOT NULL, machine_name text NOT NULL, slot int NOT NULL, note text, PRIMARY KEY (org_id, machine_name, slot));
		`)
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	addMachines := func(number int) {
		GinkgoHelper()
		exec(`INSERT INTO machines (org_id, name) SELECT ?, 'old-' || n FROM generate_series(1, ?) n`, org, number)
	}
	addColumns := func(tx *gorm.DB) {
		GinkgoHelper()
		Expect(schema.AddIdentityColumn(tx, "machines")).To(Succeed())
		Expect(schema.AddReferenceColumn(tx, "parts", "machine_uid")).To(Succeed())
		Expect(schema.EnsureReferenceTrigger(tx, parentOfPart)).To(Succeed())
	}
	// recordUpdates writes the size and the transaction of each update of machines to the table updates.
	recordUpdates := func(limit int) {
		GinkgoHelper()
		exec(`CREATE TABLE updates (size int, transaction text)`)
		exec(`CREATE FUNCTION record_update() RETURNS trigger AS $$
			BEGIN
				INSERT INTO updates SELECT count(*), txid_current() FROM changed HAVING count(*) > 0;
				IF (SELECT count(*) FROM updates) > TG_ARGV[0]::int THEN
					RAISE EXCEPTION 'interrupted';
				END IF;
				RETURN NULL;
			END; $$ LANGUAGE plpgsql`)
		exec(`CREATE TRIGGER record_update AFTER UPDATE ON machines REFERENCING NEW TABLE AS changed
			FOR EACH STATEMENT EXECUTE FUNCTION record_update(` + strconv.Itoa(limit) + `)`)
	}
	// useUIDs is a complete change of both tables.
	useUIDs := func(change *schema.Change) error {
		if done, err := schema.HasPrimaryKey(change.DB(), "machines", "uid"); err != nil || done {
			return err
		}
		steps := []func() error{
			func() error { return change.FillIdentity("machines") },
			func() error { return change.RequireValue("machines", "uid") },
			func() error {
				return change.EnsureIndex(schema.Index{Name: "machines_uid_uq", Table: "machines", Columns: []string{"uid"}, Unique: true})
			},
			func() error {
				return change.EnsureIndex(schema.Index{Name: "machines_names", Table: "machines", Columns: []string{"org_id", "name"}, Unique: true})
			},
			func() error {
				return change.EnsureForeignKey(schema.ForeignKey{Name: "fk_parts_machine", Table: "parts", Column: "machine_uid", Parent: "machines", OnDelete: schema.Cascade})
			},
			func() error { return change.FillReference(parentOfPart) },
			func() error { return change.RequireValue("parts", "machine_uid") },
			func() error {
				return change.EnsureIndex(schema.Index{Name: "parts_key", Table: "parts", Columns: []string{"machine_uid", "slot"}, Unique: true})
			},
			func() error {
				return change.WithLockedTables([]string{"machines", "parts"}, func(tx *gorm.DB) error {
					if err := schema.ReplacePrimaryKey(tx, "machines", "machines_uid_uq", "uid"); err != nil {
						return err
					}
					return schema.ReplacePrimaryKey(tx, "parts", "parts_key", "machine_uid", "slot")
				})
			},
		}
		for _, step := range steps {
			if err := step(); err != nil {
				return err
			}
		}
		return nil
	}
	schemaOf := func() []string {
		GinkgoHelper()
		return queryStrings(`
			SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || convalidated FROM pg_constraint WHERE conrelid IN ('machines'::regclass, 'parts'::regclass)
			UNION ALL SELECT i.indexrelid::regclass || pg_get_indexdef(i.indexrelid) || i.indisvalid FROM pg_index i WHERE i.indrelid IN ('machines'::regclass, 'parts'::regclass)
			UNION ALL SELECT table_name || '.' || column_name || is_nullable FROM information_schema.columns WHERE table_name IN ('machines', 'parts')
			ORDER BY 1`)
	}

	It("When a table has many rows it should fill them in batches of at most 500", func() {
		addMachines(1300)
		addColumns(db)
		recordUpdates(1000)
		Expect(online().FillIdentity("machines")).To(Succeed())
		Expect(count("machines WHERE uid IS NULL")).To(BeZero())
		Expect(count("(SELECT DISTINCT uid FROM machines) u")).To(Equal(1300))
		Expect(count("updates WHERE size > 500")).To(BeZero())
		Expect(count("(SELECT DISTINCT transaction FROM updates) t")).To(BeNumerically(">=", 3))
	})

	It("When the change is interrupted it should keep the finished batches and continue", func() {
		addMachines(1300)
		addColumns(db)
		recordUpdates(1)
		Expect(online().FillIdentity("machines")).To(MatchError(ContainSubstring("interrupted")))
		finished := queryStrings(`SELECT name || uid FROM machines WHERE uid IS NOT NULL ORDER BY 1`)
		Expect(finished).NotTo(BeEmpty())
		Expect(len(finished)).To(BeNumerically("<=", 500))

		exec(`DROP TRIGGER record_update ON machines`)
		Expect(online().FillIdentity("machines")).To(Succeed())
		uids := queryStrings(`SELECT name || uid FROM machines`)
		Expect(uids).To(HaveLen(1300))
		Expect(uids).To(ContainElements(finished))
	})

	It("When a row refers to an object that does not exist or has no UID it should leave this row and finish", func() {
		addMachines(3)
		exec(`INSERT INTO parts (org_id, machine_name, slot) SELECT ?, name, n FROM unnest(ARRAY['old-1', 'lost', 'old-2', 'old-3']) name, generate_series(1, 600) n`, org)
		addColumns(db)
		Expect(online().FillIdentity("machines")).To(Succeed())
		exec(`UPDATE machines SET uid = NULL WHERE name = 'old-3'`)
		Expect(online().FillReference(parentOfPart)).To(Succeed())
		Expect(count("parts p JOIN machines m ON m.uid = p.machine_uid AND m.name = p.machine_name")).To(Equal(1200))
		Expect(count("parts WHERE machine_uid IS NULL AND machine_name IN ('lost', 'old-3')")).To(Equal(1200))
	})

	It("When another transaction locks a row it should fill the other rows and then wait for this one", func() {
		addMachines(50)
		addColumns(db)
		writer := db.Begin()
		defer writer.Rollback()
		Expect(writer.Exec(`UPDATE machines SET note = 'kept' WHERE name = 'old-1'`).Error).To(Succeed())

		done := make(chan error, 1)
		go func() { done <- online().FillIdentity("machines") }()
		Eventually(func() int { return count("machines WHERE uid IS NULL") }, "10s", "20ms").Should(Equal(1))
		Consistently(done, "300ms").ShouldNot(Receive())
		Expect(writer.Exec(`UPDATE machines SET note = 'also kept' WHERE name = 'old-2'`).Error).To(Succeed(), "the change must not hold locks while it waits")

		Expect(writer.Commit().Error).To(Succeed())
		Eventually(done, "10s").Should(Receive(Succeed()))
		Expect(count("machines WHERE uid IS NULL")).To(BeZero())
		Expect(count("machines WHERE note IN ('kept', 'also kept')")).To(Equal(2))
	})

	It("When a row stays locked it should give up and say that a new run continues", func() {
		addMachines(2)
		addColumns(db)
		writer := db.Begin()
		defer writer.Rollback()
		Expect(writer.Exec(`UPDATE machines SET note = 'x' WHERE name = 'old-1'`).Error).To(Succeed())
		locks.GiveUpAfter = 200 * time.Millisecond
		Expect(online().FillIdentity("machines")).To(MatchError(ContainSubstring("a new run of the migration continues")))
	})

	It("When a column must have a value it should refuse rows without one and accept the change later", func() {
		addMachines(2)
		addColumns(db)
		Expect(online().RequireValue("machines", "uid")).NotTo(Succeed())
		Expect(online().FillIdentity("machines")).To(Succeed())
		for range 2 {
			Expect(online().RequireValue("machines", "uid")).To(Succeed())
			Expect(queryStrings(`SELECT is_nullable::text FROM information_schema.columns WHERE table_name = 'machines' AND column_name = 'uid'`)).To(Equal([]string{"NO"}))
			Expect(count("pg_constraint WHERE contype = 'c' AND conrelid = 'machines'::regclass")).To(BeZero())
		}
	})

	It("When a foreign key exists without validation it should validate it", func() {
		addMachines(2)
		addColumns(db)
		Expect(online().FillIdentity("machines")).To(Succeed())
		exec(`CREATE UNIQUE INDEX machines_uid_uq ON machines (uid)`)
		key := schema.ForeignKey{Name: "fk_parts_machine", Table: "parts", Column: "machine_uid", Parent: "machines", OnDelete: schema.Cascade, NotValid: true}
		Expect(online().EnsureForeignKey(key)).To(Succeed())
		validated := `SELECT convalidated::text FROM pg_constraint WHERE conname = 'fk_parts_machine'`
		Expect(queryStrings(validated)).To(Equal([]string{"false"}))
		key.NotValid = false
		Expect(online().EnsureForeignKey(key)).To(Succeed())
		Expect(queryStrings(validated)).To(Equal([]string{"true"}))
	})

	Context("last transaction", func() {
		blockMachines := func() *gorm.DB {
			GinkgoHelper()
			writer := db.Begin()
			Expect(writer.Exec(`LOCK TABLE machines IN ROW EXCLUSIVE MODE`).Error).To(Succeed())
			return writer
		}

		It("When a table is locked it should repeat the transaction without stopping other writers for long", func() {
			writer := blockMachines()
			defer writer.Rollback()
			var attempts atomic.Int32
			done := make(chan error, 1)
			go func() {
				done <- online().WithLockedTables([]string{"parts", "machines"}, func(tx *gorm.DB) error {
					attempts.Add(1)
					return tx.Exec(`ALTER TABLE machines ADD COLUMN finished int`).Error
				})
			}()
			for range 20 {
				start := time.Now()
				Expect(db.Exec(`INSERT INTO parts (org_id, machine_name, slot) SELECT ?, 'any', count(*) FROM parts`, org).Error).To(Succeed())
				Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
			}
			Consistently(done, "300ms").ShouldNot(Receive())
			Expect(attempts.Load()).To(BeZero())

			Expect(writer.Commit().Error).To(Succeed())
			Eventually(done, "10s").Should(Receive(Succeed()))
			Expect(attempts.Load()).To(Equal(int32(1)))
			Expect(count("information_schema.columns WHERE column_name = 'finished'")).To(Equal(1))
		})

		It("When the tables stay locked it should give up and say that a new run continues", func() {
			writer := blockMachines()
			defer writer.Rollback()
			locks.GiveUpAfter = 200 * time.Millisecond
			Expect(online().WithLockedTables([]string{"machines"}, func(*gorm.DB) error { return nil })).
				To(MatchError(And(ContainSubstring("machines"), ContainSubstring("a new run of the migration continues"))))
		})

		It("When the change itself fails it should undo it and not repeat it", func() {
			attempts := 0
			failure := errors.New("wrong statement")
			Expect(online().WithLockedTables([]string{"machines"}, func(tx *gorm.DB) error {
				attempts++
				Expect(tx.Exec(`ALTER TABLE machines ADD COLUMN finished int`).Error).To(Succeed())
				return failure
			})).To(MatchError(failure))
			Expect(attempts).To(Equal(1))
			Expect(count("information_schema.columns WHERE column_name = 'finished'")).To(BeZero())
		})
	})

	It("When rows are written by name during the whole change it should lose no write and give each row its UID", func() {
		addMachines(3000)
		exec(`INSERT INTO parts (org_id, machine_name, slot) SELECT org_id, name, n FROM machines, generate_series(1, 3) n`)
		addColumns(db)

		stop, stopped := make(chan struct{}), make(chan struct{})
		var writeErr error
		rounds := 0
		go func() {
			defer close(stopped)
			for ; ; rounds++ {
				select {
				case <-stop:
					return
				default:
				}
				statements := fmt.Sprintf(`
					INSERT INTO machines (org_id, name) VALUES ('%[1]s', 'new-%[2]d');
					INSERT INTO parts (org_id, machine_name, slot) VALUES ('%[1]s', 'new-%[2]d', 1), ('%[1]s', 'old-%[3]d', 100 + %[2]d);
					UPDATE machines SET note = 'changed' WHERE org_id = '%[1]s' AND name = 'old-%[4]d';
					UPDATE parts SET note = 'changed' WHERE org_id = '%[1]s' AND machine_name = 'old-%[4]d';
					DELETE FROM parts WHERE org_id = '%[1]s' AND machine_name = 'old-%[5]d';
					DELETE FROM machines WHERE org_id = '%[1]s' AND name = 'old-%[5]d'`,
					org, rounds, 1001+rounds%2000, 3000-rounds%2000, min(rounds+1, 1000))
				for statement := range strings.SplitSeq(statements, ";") {
					if writeErr = db.Exec(statement).Error; writeErr != nil {
						return
					}
				}
			}
		}()
		err := db.Connection(func(conn *gorm.DB) error {
			return useUIDs(schema.ChangeOnline(conn.Session(&gorm.Session{NewDB: true}), log, locks))
		})
		close(stop)
		Eventually(stopped, "10s").Should(BeClosed())
		Expect(err).NotTo(HaveOccurred())
		Expect(writeErr).NotTo(HaveOccurred())
		Expect(rounds).To(BeNumerically(">", 1))
		Expect(count("machines WHERE name LIKE 'new-%'")).To(Equal(rounds))
		Expect(count("parts p LEFT JOIN machines m ON m.uid = p.machine_uid AND m.name = p.machine_name WHERE m.uid IS NULL")).To(BeZero())
	})

	It("When a change runs again or in one transaction it should give the same schema", func() {
		addMachines(10)
		exec(`INSERT INTO parts (org_id, machine_name, slot) SELECT org_id, name, 1 FROM machines`)
		addColumns(db)
		Expect(useUIDs(online())).To(Succeed())
		expected := schemaOf()
		Expect(expected).To(ContainElements(
			ContainSubstring("machines_pkey PRIMARY KEY (uid)"),
			ContainSubstring("parts_pkey PRIMARY KEY (machine_uid, slot)"),
		))
		uids := queryStrings(`SELECT name || uid FROM machines ORDER BY 1`)
		Expect(useUIDs(online())).To(Succeed())
		Expect(schemaOf()).To(Equal(expected))
		Expect(queryStrings(`SELECT name || uid FROM machines ORDER BY 1`)).To(Equal(uids))

		exec(`DROP TABLE parts, machines`)
		exec(`
			CREATE TABLE machines (org_id uuid NOT NULL, name text NOT NULL, note text, PRIMARY KEY (org_id, name));
			CREATE TABLE parts (org_id uuid NOT NULL, machine_name text NOT NULL, slot int NOT NULL, note text, PRIMARY KEY (org_id, machine_name, slot));
		`)
		addMachines(10)
		exec(`INSERT INTO parts (org_id, machine_name, slot) SELECT org_id, name, 1 FROM machines`)
		Expect(db.Transaction(func(tx *gorm.DB) error {
			addColumns(tx)
			return useUIDs(schema.ChangeInTransaction(tx))
		})).To(Succeed())
		Expect(schemaOf()).To(Equal(expected))
	})
})
