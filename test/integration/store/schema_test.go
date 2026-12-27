package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/schema"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var _ = Describe("Schema helpers", func() {
	var (
		log    *logrus.Logger
		ctx    context.Context
		cfg    *config.Config
		db     *gorm.DB
		dbName string
	)

	orgA := uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	orgB := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		db = db.WithContext(ctx)
		Expect(db.Exec(`
			CREATE TABLE parents (org_id uuid NOT NULL, name text NOT NULL, PRIMARY KEY (org_id, name));
			CREATE TABLE builds (org_id uuid NOT NULL, name text NOT NULL, uid uuid NOT NULL DEFAULT gen_random_uuid());
			CREATE TABLE children (id int PRIMARY KEY, org_id uuid NOT NULL, owner text, parent_name text, note text, status jsonb);
		`).Error).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	exec := func(sql string, args ...any) {
		GinkgoHelper()
		Expect(db.Exec(sql, args...).Error).To(Succeed())
	}
	queryString := func(sql string, args ...any) string {
		GinkgoHelper()
		var value *string
		Expect(db.Raw(sql, args...).Scan(&value).Error).To(Succeed())
		if value == nil {
			return ""
		}
		return *value
	}
	twice := func(run func() error) {
		GinkgoHelper()
		Expect(run()).To(Succeed())
		Expect(run()).To(Succeed(), "a second run must change nothing")
	}
	parentsWithUID := func() {
		GinkgoHelper()
		Expect(schema.AddIdentityColumn(db, "parents")).To(Succeed())
		exec(`INSERT INTO parents (org_id, name) VALUES (?, 'one'), (?, 'two'), (?, 'one'), (?, 'only-b')`, orgA, orgA, orgB, orgB)
		Expect(schema.EnsureIndex(db, schema.Index{Name: "parents_uid", Table: "parents", Columns: []string{"uid"}, Unique: true}, false)).To(Succeed())
	}
	parentUID := func(org uuid.UUID, name string) string {
		GinkgoHelper()
		uid := queryString(`SELECT uid::text FROM parents WHERE org_id = ? AND name = ?`, org, name)
		Expect(uid).NotTo(BeEmpty())
		return uid
	}

	It("When a table has no rows it should be reported as empty", func() {
		Expect(schema.TableIsEmpty(db, "parents")).To(BeTrue())
		exec(`INSERT INTO parents VALUES (?, 'one')`, orgA)
		Expect(schema.TableIsEmpty(db, "parents")).To(BeFalse())
	})

	It("When an identity column is added it should leave old rows empty and give new rows a UID", func() {
		exec(`INSERT INTO parents (org_id, name) VALUES (?, 'old')`, orgA)
		twice(func() error { return schema.AddIdentityColumn(db, "parents") })
		exec(`INSERT INTO parents (org_id, name) VALUES (?, 'new')`, orgA)
		Expect(queryString(`SELECT uid::text FROM parents WHERE name = 'old'`)).To(BeEmpty())
		Expect(queryString(`SELECT uid::text FROM parents WHERE name = 'new'`)).NotTo(BeEmpty())
	})

	It("When the primary key is replaced it should keep its name and refuse duplicate UIDs", func() {
		parentsWithUID()
		twice(func() error { return schema.ReplacePrimaryKey(db, "parents", "parents_uid", "uid") })
		Expect(queryString(`SELECT conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'parents'::regclass AND contype = 'p'`)).
			To(Equal("parents_pkey PRIMARY KEY (uid)"))
		Expect(db.Exec(`INSERT INTO parents (org_id, name, uid) VALUES (?, 'three', ?)`, orgA, parentUID(orgA, "one")).Error).
			To(MatchError(gorm.ErrDuplicatedKey))
	})

	It("When a table becomes identified by UID it should replace the key and remove what depends on it", func() {
		exec(`CREATE INDEX parents_names ON parents (org_id, name)`)
		exec(`ALTER TABLE children ADD CONSTRAINT children_parent_fk FOREIGN KEY (org_id, parent_name) REFERENCES parents (org_id, name)`)
		Expect(schema.AddIdentityColumn(db, "parents")).To(Succeed())
		exec(`INSERT INTO parents (org_id, name) VALUES (?, 'one')`, orgA)

		twice(func() error { return schema.IdentifyByUID(db, "parents", "uid", "parents_names") })
		Expect(queryString(`SELECT string_agg(conname || ' ' || pg_get_constraintdef(oid), ', ') FROM pg_constraint WHERE 'parents'::regclass IN (conrelid, confrelid)`)).
			To(Equal("parents_pkey PRIMARY KEY (uid)"))
		Expect(queryString(`SELECT string_agg(indexname, ',') FROM pg_indexes WHERE tablename = 'parents'`)).To(Equal("parents_pkey"))
	})

	It("When an earlier run left an invalid index it should create the index again", func() {
		exec(`INSERT INTO builds (org_id, name) VALUES (?, 'same'), (?, 'same')`, orgA, orgA)
		index := schema.Index{Name: "builds_name", Table: "builds", Columns: []string{"org_id", "name"}, Unique: true}
		Expect(schema.EnsureIndex(db, index, true)).NotTo(Succeed())
		valid := `SELECT indisvalid::text FROM pg_index WHERE indexrelid = to_regclass('builds_name')`
		Expect(queryString(valid)).To(Equal("false"))

		exec(`DELETE FROM builds`)
		twice(func() error { return schema.EnsureIndex(db, index, true) })
		Expect(queryString(valid)).To(Equal("true"))
	})

	It("When a foreign key is added it should follow a changed UID and clear the UID of a deleted parent", func() {
		parentsWithUID()
		Expect(schema.AddReferenceColumn(db, "children", "owner_uid")).To(Succeed())
		twice(func() error {
			return schema.EnsureForeignKey(db, schema.ForeignKey{Name: "children_owner_fk", Table: "children", Column: "owner_uid", Parent: "parents", OnDelete: schema.SetNull})
		})
		exec(`INSERT INTO children (id, org_id, owner_uid) VALUES (1, ?, ?)`, orgA, parentUID(orgA, "one"))

		exec(`UPDATE parents SET uid = gen_random_uuid() WHERE org_id = ? AND name = 'one'`, orgA)
		Expect(queryString(`SELECT owner_uid::text FROM children`)).To(Equal(parentUID(orgA, "one")))

		exec(`DELETE FROM parents WHERE org_id = ? AND name = 'one'`, orgA)
		Expect(queryString(`SELECT count(*)::text FROM children WHERE owner_uid IS NULL`)).To(Equal("1"))
		Expect(db.Exec(`UPDATE children SET owner_uid = gen_random_uuid()`).Error).To(MatchError(gorm.ErrForeignKeyViolated))
	})

	It("When a foreign key is added without validation it should accept old rows until it is validated", func() {
		parentsWithUID()
		Expect(schema.AddReferenceColumn(db, "children", "owner_uid")).To(Succeed())
		exec(`INSERT INTO children (id, org_id, owner_uid) VALUES (1, ?, gen_random_uuid())`, orgA)
		key := schema.ForeignKey{Name: "children_owner_fk", Table: "children", Column: "owner_uid", Parent: "parents", OnDelete: schema.Cascade, NotValid: true}
		twice(func() error { return schema.EnsureForeignKey(db, key) })

		key.NotValid = false
		Expect(schema.EnsureForeignKey(db, key)).To(MatchError(gorm.ErrForeignKeyViolated))
		exec(`UPDATE children SET owner_uid = NULL`)
		twice(func() error { return schema.EnsureForeignKey(db, key) })
		Expect(queryString(`SELECT convalidated::text FROM pg_constraint WHERE conname = 'children_owner_fk'`)).To(Equal("true"))
	})

	Context("reference triggers", func() {
		BeforeEach(func() {
			parentsWithUID()
			exec(`INSERT INTO builds (org_id, name) VALUES (?, 'one')`, orgA)
			for _, column := range []string{"owner_uid", "parent_uid", "status_uid"} {
				Expect(schema.AddReferenceColumn(db, "children", column)).To(Succeed())
			}
			twice(func() error {
				return schema.EnsureReferenceTrigger(db, schema.Reference{
					Table: "children", Column: "owner_uid", NameColumn: "owner",
					Targets: []schema.Target{
						{Table: "parents", Name: schema.OwnerOfKind("owner", "Parent")},
						{Table: "builds", Name: schema.OwnerOfKind("owner", "Build")},
					},
				})
			})
		})

		ownerUID := func() string {
			GinkgoHelper()
			return queryString(`SELECT owner_uid::text FROM children WHERE id = 1`)
		}

		DescribeTable("a row is inserted with only the name of its owner",
			func(owner any, want func() string) {
				exec(`INSERT INTO children (id, org_id, owner) VALUES (1, ?, ?)`, orgA, owner)
				Expect(ownerUID()).To(Equal(want()))
			},
			Entry("When the owner exists it should store its UID", "Parent/one", func() string { return parentUID(orgA, "one") }),
			Entry("When the owner has another kind it should look in the table of this kind", "Build/one", func() string { return queryString(`SELECT uid::text FROM builds`) }),
			Entry("When the owner exists only in another organization it should store no UID", "Parent/only-b", func() string { return "" }),
			Entry("When the owner does not exist it should store no UID", "Parent/none", func() string { return "" }),
			Entry("When the owner has an unknown kind it should store no UID", "Other/one", func() string { return "" }),
			Entry("When there is no owner it should store no UID", nil, func() string { return "" }),
		)

		It("When a statement contains the UID it should keep it", func() {
			exec(`INSERT INTO children (id, org_id, owner, owner_uid) VALUES (1, ?, 'Parent/one', ?)`, orgA, parentUID(orgA, "two"))
			Expect(ownerUID()).To(Equal(parentUID(orgA, "two")))
			exec(`UPDATE children SET owner = 'Parent/two', owner_uid = ?`, parentUID(orgA, "one"))
			Expect(ownerUID()).To(Equal(parentUID(orgA, "one")))
		})

		It("When only the name changes it should store the UID of the new owner", func() {
			exec(`INSERT INTO children (id, org_id, owner) VALUES (1, ?, 'Parent/one')`, orgA)
			exec(`UPDATE children SET owner = 'Parent/two'`)
			Expect(ownerUID()).To(Equal(parentUID(orgA, "two")))
			exec(`UPDATE children SET owner = NULL`)
			Expect(ownerUID()).To(BeEmpty())
		})

		It("When the name does not change it should not link the row to a new object with this name", func() {
			exec(`INSERT INTO children (id, org_id, owner) VALUES (1, ?, 'Parent/one')`, orgA)
			exec(`UPDATE children SET owner_uid = NULL`)
			exec(`UPDATE children SET owner = 'Parent/one', note = 'changed'`)
			Expect(ownerUID()).To(BeEmpty())
		})

		It("When a required object does not exist it should fail like a foreign key", func() {
			required := schema.Reference{
				Table: "children", Column: "parent_uid", NameColumn: "parent_name", Required: true,
				Targets: []schema.Target{{Table: "parents", Name: schema.NameIn("parent_name")}},
			}
			Expect(schema.EnsureReferenceTrigger(db, required)).To(Succeed())

			exec(`INSERT INTO children (id, org_id, parent_name) VALUES (1, ?, 'two')`, orgA)
			Expect(queryString(`SELECT parent_uid::text FROM children`)).To(Equal(parentUID(orgA, "two")))
			for _, name := range []string{"none", "only-b"} {
				Expect(db.Exec(`INSERT INTO children (id, org_id, parent_name) VALUES (2, ?, ?)`, orgA, name).Error).
					To(MatchError(gorm.ErrForeignKeyViolated))
			}
		})

		It("When the name is a field of a JSON column it should store the UID", func() {
			Expect(schema.EnsureReferenceTrigger(db, schema.Reference{
				Table: "children", Column: "status_uid", NameColumn: "status",
				Targets: []schema.Target{{Table: "parents", Name: schema.JSONField("status", "parentName")}},
			})).To(Succeed())
			exec(`INSERT INTO children (id, org_id, status) VALUES (1, ?, '{"parentName": "one"}')`, orgA)
			Expect(queryString(`SELECT status_uid::text FROM children`)).To(Equal(parentUID(orgA, "one")))
			exec(`UPDATE children SET status = '{"parentName": "two"}'`)
			Expect(queryString(`SELECT status_uid::text FROM children`)).To(Equal(parentUID(orgA, "two")))
		})

		It("When the organization is in another column it should look there", func() {
			exec(`ALTER TABLE children ADD COLUMN parent_org uuid`)
			Expect(schema.EnsureReferenceTrigger(db, schema.Reference{
				Table: "children", Column: "parent_uid", NameColumn: "parent_name", OrgColumn: "parent_org",
				Targets: []schema.Target{{Table: "parents", Name: schema.NameIn("parent_name")}},
			})).To(Succeed())
			exec(`INSERT INTO children (id, org_id, parent_org, parent_name) VALUES (1, ?, ?, 'one')`, orgA, orgB)
			Expect(queryString(`SELECT parent_uid::text FROM children`)).To(Equal(parentUID(orgB, "one")))
		})

		It("When a reference is complete it should fill old rows and add the index, the key, and the trigger", func() {
			exec(`INSERT INTO children (id, org_id, parent_name) VALUES (1, ?, 'one')`, orgA)
			reference := schema.Reference{
				Table: "children", Column: "parent_uid", NameColumn: "parent_name", Required: true,
				Targets: []schema.Target{{Table: "parents", Name: schema.NameIn("parent_name")}},
			}
			twice(func() error { return schema.EnsureReference(db, reference, schema.Refuse) })

			Expect(queryString(`SELECT parent_uid::text FROM children WHERE id = 1`)).To(Equal(parentUID(orgA, "one")))
			Expect(queryString(`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_children_parent_uid'`)).To(HaveSuffix("(parent_uid)"))
			Expect(db.Exec(`DELETE FROM parents WHERE org_id = ? AND name = 'one'`, orgA).Error).To(MatchError(gorm.ErrForeignKeyViolated))
			Expect(db.Exec(`UPDATE children SET parent_uid = NULL`).Error).To(MatchError(ContainSubstring("null value")))
			exec(`INSERT INTO children (id, org_id, parent_name) VALUES (2, ?, 'two')`, orgA)
			Expect(queryString(`SELECT parent_uid::text FROM children WHERE id = 2`)).To(Equal(parentUID(orgA, "two")))
		})

		It("When existing rows are filled it should link them in their organization", func() {
			exec(`ALTER TABLE children DISABLE TRIGGER USER`)
			exec(`INSERT INTO children (id, org_id, owner) VALUES (1, ?, 'Parent/one'), (2, ?, 'Parent/one'), (3, ?, 'Parent/only-b')`, orgA, orgB, orgA)
			exec(`ALTER TABLE children ENABLE TRIGGER USER`)
			reference := schema.Reference{
				Table: "children", Column: "owner_uid", NameColumn: "owner",
				Targets: []schema.Target{{Table: "parents", Name: schema.OwnerOfKind("owner", "Parent")}},
			}
			twice(func() error { return schema.FillReference(db, reference) })
			Expect(queryString(`SELECT owner_uid::text FROM children WHERE id = 1`)).To(Equal(parentUID(orgA, "one")))
			Expect(queryString(`SELECT owner_uid::text FROM children WHERE id = 2`)).To(Equal(parentUID(orgB, "one")))
			Expect(queryString(`SELECT owner_uid::text FROM children WHERE id = 3`)).To(BeEmpty())
		})
	})
})
