package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	canaryservice "github.com/flightctl/flightctl/internal/service/canary"
	"github.com/flightctl/flightctl/internal/store"
	canarystore "github.com/flightctl/flightctl/internal/store/canary"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/tasks"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// unreadableCheckpoint fails to read one checkpoint while err is set.
type unreadableCheckpoint struct {
	tasks.CheckpointStore
	key string
	err error
}

func (c *unreadableCheckpoint) Get(ctx context.Context, consumer, key string) ([]byte, error) {
	if c.err != nil && key == c.key {
		return nil, c.err
	}
	return c.CheckpointStore.Get(ctx, consumer, key)
}

var _ = Describe("Encryption migration", func() {
	var (
		log    *logrus.Logger
		ctx    context.Context
		orgId  uuid.UUID
		cfg    *config.Config
		dbName string
		db     *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())

		orgId = uuid.New()
		organizationStore := organizationstore.NewOrganizationStore(db)
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgId)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	seedPlaintextRepository := func(name, password string) {
		GinkgoHelper()
		var spec domain.RepositorySpec
		Expect(spec.FromGitRepoSpec(domain.GitRepoSpec{
			Url: "https://example.com/" + name + ".git",
			HttpConfig: &domain.HttpConfig{
				Username: lo.ToPtr("user"),
				Password: lo.ToPtr(password),
			},
		})).To(Succeed())
		raw, err := json.Marshal(spec)
		Expect(err).ToNot(HaveOccurred())

		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO repositories (org_id, name, generation, resource_version, created_at, updated_at, spec)
			 VALUES (?, ?, 1, 1, NOW(), NOW(), ?::jsonb)`,
			orgId, name, string(raw),
		).Error).To(Succeed())
	}

	seedPlaintextAuthProvider := func(name, secret string) {
		GinkgoHelper()
		var assignment domain.AuthOrganizationAssignment
		Expect(assignment.FromAuthStaticOrganizationAssignment(domain.AuthStaticOrganizationAssignment{
			Type:             domain.AuthStaticOrganizationAssignmentTypeStatic,
			OrganizationName: "default-org",
		})).To(Succeed())
		var roleAssignment domain.AuthRoleAssignment
		Expect(roleAssignment.FromAuthStaticRoleAssignment(domain.AuthStaticRoleAssignment{
			Type:  domain.AuthStaticRoleAssignmentTypeStatic,
			Roles: []string{domain.ExternalRoleViewer},
		})).To(Succeed())

		var spec domain.AuthProviderSpec
		Expect(spec.FromOIDCProviderSpec(domain.OIDCProviderSpec{
			ProviderType:           domain.Oidc,
			Issuer:                 "https://issuer.example.com/" + name,
			ClientId:               "client-" + name,
			ClientSecret:           secret,
			OrganizationAssignment: assignment,
			RoleAssignment:         roleAssignment,
		})).To(Succeed())
		raw, err := json.Marshal(spec)
		Expect(err).ToNot(HaveOccurred())

		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO auth_providers (org_id, name, generation, resource_version, created_at, updated_at, spec)
			 VALUES (?, ?, 1, 1, NOW(), NOW(), ?::jsonb)`,
			orgId, name, string(raw),
		).Error).To(Succeed())
	}

	seedPlaintextEnrollmentHookNotifySecret := func(deviceName string, actionIndex int, bearerToken string) {
		GinkgoHelper()
		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO enrollment_hook_notify_secrets (org_id, device_name, action_index, bearer_token, created_at)
			 VALUES (?, ?, ?, ?, NOW())`,
			orgId, deviceName, actionIndex, bearerToken,
		).Error).To(Succeed())
	}

	newMigrator := func() *tasks.EncryptionMigrator {
		GinkgoHelper()
		cp := checkpointstore.NewCheckpointStore(db, log.WithField("pkg", "checkpoint-store"))
		migrator := tasks.NewEncryptionMigrator(ctx, db, encryption.GlobalManager(), cp, nil, nil, nil, log)
		migrator.SetBatchSize(1)
		return migrator
	}

	runUntilComplete := func(migrator *tasks.EncryptionMigrator, kind string, org uuid.UUID) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			report, err := migrator.RunBatch(ctx, kind, org)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(report.Complete).To(BeTrue())
		}).WithPolling(50 * time.Millisecond).WithTimeout(5 * time.Second).Should(Succeed())
	}

	It("When Repository and AuthProvider specs are plaintext it should migrate them to the active key", func() {
		seedPlaintextRepository("repo-plain", "repo-secret")
		seedPlaintextAuthProvider("ap-plain", "auth-secret")
		seedPlaintextEnrollmentHookNotifySecret("notify-device", 0, "notify-secret-0")
		seedPlaintextEnrollmentHookNotifySecret("notify-device", 1, "notify-secret-1")
		migrator := newMigrator()

		runUntilComplete(migrator, domain.RepositoryKind, orgId)
		runUntilComplete(migrator, domain.AuthProviderKind, orgId)
		runUntilComplete(migrator, domain.DeviceKind, orgId)
		runUntilComplete(migrator, domain.EnrollmentHookPolicyKind, orgId)
		runUntilComplete(migrator, model.EnrollmentHookNotifySecretKind, orgId)

		var repo model.Repository
		Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", orgId, "repo-plain").Error).To(Succeed())
		repoJSON, err := json.Marshal(repo.Spec.Data)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(repoJSON)).ToNot(ContainSubstring("repo-secret"))
		Expect(string(repoJSON)).To(ContainSubstring("enc:v1:default:"))

		var ap model.AuthProvider
		Expect(db.WithContext(ctx).First(&ap, "org_id = ? AND name = ?", orgId, "ap-plain").Error).To(Succeed())
		apJSON, err := json.Marshal(ap.Spec.Data)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(apJSON)).ToNot(ContainSubstring("auth-secret"))
		Expect(string(apJSON)).To(ContainSubstring("enc:v1:default:"))

		for actionIndex, bearerToken := range map[int]string{0: "notify-secret-0", 1: "notify-secret-1"} {
			var secret model.EnrollmentHookNotifySecret
			Expect(db.WithContext(ctx).First(&secret, "org_id = ? AND device_name = ? AND action_index = ?", orgId, "notify-device", actionIndex).Error).To(Succeed())
			Expect(secret.BearerToken).To(ContainSubstring("enc:v1:default:"))
			Expect(decryptString(secret.BearerToken)).To(Equal(bearerToken))
		}

		work, err := migrator.IncompleteWork(ctx)
		Expect(err).ToNot(HaveOccurred())
		for _, item := range work {
			Expect(item.OrgID).ToNot(Equal(orgId), "migrated org should not remain incomplete")
		}
	})

	It("When the instance identity private key is plaintext it should migrate it to the active key", func() {
		const privateKey = "instance-private-key"
		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO instance_identity (id, instance_id, private_key, csr, created_at, updated_at)
			 VALUES (?, ?, ?, ?, NOW(), NOW())`,
			model.InstanceIdentityRowID, uuid.New(), privateKey, []byte("csr"),
		).Error).To(Succeed())
		migrator := newMigrator()

		work, err := migrator.IncompleteWork(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(work).To(ContainElement(tasks.EncryptionMigrationWork{Kind: model.InstanceIdentityKind, OrgID: uuid.Nil}))

		runUntilComplete(migrator, model.InstanceIdentityKind, uuid.Nil)

		var stored model.InstanceIdentity
		Expect(db.WithContext(ctx).First(&stored, model.InstanceIdentityRowID).Error).To(Succeed())
		Expect(stored.PrivateKey).To(ContainSubstring("enc:v1:default:"))
		Expect(decryptString(stored.PrivateKey)).To(Equal(privateKey))

		work, err = migrator.IncompleteWork(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(work).ToNot(ContainElement(tasks.EncryptionMigrationWork{Kind: model.InstanceIdentityKind, OrgID: uuid.Nil}))
	})

	It("When Device rendered fields are plaintext it should migrate them to the active key", func() {
		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO devices (org_id, name, generation, resource_version, created_at, updated_at, rendered_config, rendered_applications)
			 VALUES (?, ?, 1, 1, NOW(), NOW(), ?::jsonb, ?::jsonb)`,
			orgId, "dev-plain",
			`[{"inline":[{"path":"/etc/file","content":"device-secret","mode":420}],"name":""}]`,
			`[{"appType":"container","name":"app","image":"img:v1","envVars":{"TOKEN":"app-secret"}}]`,
		).Error).To(Succeed())

		migrator := newMigrator()
		runUntilComplete(migrator, domain.DeviceKind, orgId)

		var device model.Device
		Expect(db.WithContext(ctx).First(&device, "org_id = ? AND name = ?", orgId, "dev-plain").Error).To(Succeed())
		cfgJSON, err := json.Marshal(device.RenderedConfig)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(cfgJSON)).ToNot(ContainSubstring("device-secret"))
		Expect(string(cfgJSON)).To(ContainSubstring("enc:v1:default:"))
		appsJSON, err := json.Marshal(device.RenderedApplications)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(appsJSON)).ToNot(ContainSubstring("app-secret"))
		Expect(string(appsJSON)).To(ContainSubstring("enc:v1:default:"))
	})

	It("When only configuration resources exist it should migrate and rotate their encryption", func() {
		const payload = `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"device","password":"resource-migration-sentinel"},"consumers":[{"type":"os"}]}]}]`
		Expect(db.WithContext(ctx).Exec(`INSERT INTO devices (org_id, name, generation, resource_version, created_at, updated_at, rendered_config_resources) VALUES (?, ?, 1, 1, NOW(), NOW(), ?::jsonb)`, orgId, "resources-only", payload).Error).To(Succeed())
		migrator := newMigrator()
		runUntilComplete(migrator, domain.DeviceKind, orgId)
		var device model.Device
		Expect(db.WithContext(ctx).First(&device, "org_id = ? AND name = ?", orgId, "resources-only").Error).To(Succeed())
		Expect(string(device.RenderedConfigResources.Data)).To(ContainSubstring("enc:v1:default:"))
		Expect(string(device.RenderedConfigResources.Data)).ToNot(ContainSubstring("resource-migration-sentinel"))
		strategy := addEncryptionKey("resources-rotated")
		defer func() { Expect(strategy.SetActiveKey("default")).To(Succeed()) }()
		Expect(strategy.SetActiveKey("resources-rotated")).To(Succeed())
		runUntilComplete(newMigrator(), domain.DeviceKind, orgId)
		Expect(db.WithContext(ctx).First(&device, "org_id = ? AND name = ?", orgId, "resources-only").Error).To(Succeed())
		Expect(string(device.RenderedConfigResources.Data)).To(ContainSubstring("enc:v1:resources-rotated:"))
		var ciphertext string
		Expect(json.Unmarshal(device.RenderedConfigResources.Data, &ciphertext)).To(Succeed())
		Expect(decryptString(ciphertext)).To(MatchJSON(payload))
	})

	It("When interrupted mid-scan it should resume from the checkpoint", func() {
		seedPlaintextRepository("repo-a", "secret-a")
		seedPlaintextRepository("repo-b", "secret-b")
		migrator := newMigrator()

		report, err := migrator.RunBatch(ctx, domain.RepositoryKind, orgId)
		Expect(err).ToNot(HaveOccurred())
		Expect(report.Complete).To(BeFalse())
		Expect(report.Updated).To(Equal(1))

		migrator = newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)

		for _, name := range []string{"repo-a", "repo-b"} {
			var repo model.Repository
			Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", orgId, name).Error).To(Succeed())
			raw, err := json.Marshal(repo.Spec.Data)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(raw)).To(ContainSubstring("enc:v1:default:"))
		}
	})

	It("When the active key target changes it should reset a completed checkpoint", func() {
		seedPlaintextRepository("repo-reset", "reset-secret")
		migrator := newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)

		cp := checkpointstore.NewCheckpointStore(db, log.WithField("pkg", "checkpoint-store"))
		stale, err := json.Marshal(tasks.EncryptionMigrationCheckpoint{
			TargetActiveKeyID: "stale-key",
			Complete:          true,
			LastName:          "repo-reset",
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(cp.Set(ctx, tasks.EncryptionMigrationConsumer, tasks.EncryptionMigrationCheckpointKey(domain.RepositoryKind, orgId), stale)).To(Succeed())

		needs, err := migrator.NeedsMigration(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(needs).To(BeTrue())

		report, err := migrator.RunBatch(ctx, domain.RepositoryKind, orgId)
		Expect(err).ToNot(HaveOccurred())
		Expect(report.ActiveKeyID).To(Equal("default"))
		Expect(report.Complete).To(BeFalse())
	})

	It("When two workers contend for an org lease only one acquires it", func() {
		sqlDB, err := db.DB()
		Expect(err).ToNot(HaveOccurred())
		sqlDB.SetMaxOpenConns(5)

		// Two locker instances; each TryLock pins its own session-scoped Conn.
		locker1 := tasks.NewPostgresEncryptionMigrationLocker(db)
		locker2 := tasks.NewPostgresEncryptionMigrationLocker(db)
		key := domain.RepositoryKind + ":" + orgId.String()
		unlock1, ok1, err := locker1.TryLock(ctx, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(ok1).To(BeTrue())

		_, ok2, err := locker2.TryLock(ctx, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(ok2).To(BeFalse())

		Expect(unlock1()).To(Succeed())

		unlock3, ok3, err := locker2.TryLock(ctx, key)
		Expect(err).ToNot(HaveOccurred())
		Expect(ok3).To(BeTrue())
		Expect(unlock3()).To(Succeed())
	})

	It("When key rotates migration should re-encrypt all rows with the new key", func() {
		seedPlaintextRepository("repo-rotate", "rotate-secret")
		migrator := newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)

		var repo model.Repository
		Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", orgId, "repo-rotate").Error).To(Succeed())
		specJSON, err := json.Marshal(repo.Spec.Data)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(specJSON)).To(ContainSubstring("enc:v1:default:"))

		v1 := addEncryptionKey("mig-rotated")
		Expect(v1.SetActiveKey("mig-rotated")).To(Succeed())
		defer func() { Expect(v1.SetActiveKey("default")).To(Succeed()) }()

		migrator = newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)

		Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", orgId, "repo-rotate").Error).To(Succeed())
		specJSON, err = json.Marshal(repo.Spec.Data)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(specJSON)).To(ContainSubstring("enc:v1:mig-rotated:"))
		Expect(string(specJSON)).ToNot(ContainSubstring("enc:v1:default:"))

		Expect(decryptString(readStoredRepoPassword(db, ctx, orgId, "repo-rotate"))).To(Equal("rotate-secret"))
	})

	It("When key changes mid-migration it should restart and re-encrypt everything with the final key", func() {
		seedPlaintextRepository("repo-1", "secret-1")
		seedPlaintextRepository("repo-2", "secret-2")
		seedPlaintextRepository("repo-3", "secret-3")

		v1 := addEncryptionKey("key-b")
		Expect(v1.SetActiveKey("key-b")).To(Succeed())
		defer func() { Expect(v1.SetActiveKey("default")).To(Succeed()) }()

		// newMigrator sets batchSize=1, so each RunBatch processes exactly one row.
		// After one batch: repo-1 is on key-b, repo-2 and repo-3 are still plaintext.
		migrator := newMigrator()
		report, err := migrator.RunBatch(ctx, domain.RepositoryKind, orgId)
		Expect(err).ToNot(HaveOccurred())
		Expect(report.Complete).To(BeFalse())
		Expect(report.Updated).To(Equal(1))

		var repo1 model.Repository
		Expect(db.WithContext(ctx).First(&repo1, "org_id = ? AND name = ?", orgId, "repo-1").Error).To(Succeed())
		repo1SpecJSON, err := json.Marshal(repo1.Spec.Data)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(repo1SpecJSON)).To(ContainSubstring("enc:v1:key-b:"), "repo-1 should be on key-b after first batch")

		addEncryptionKey("key-c")
		Expect(v1.SetActiveKey("key-c")).To(Succeed())

		migrator = newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)

		for i, name := range []string{"repo-1", "repo-2", "repo-3"} {
			var repo model.Repository
			Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", orgId, name).Error).To(Succeed())
			specJSON, err := json.Marshal(repo.Spec.Data)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(specJSON)).To(ContainSubstring("enc:v1:key-c:"), "repo %s should be on key-c", name)
			Expect(string(specJSON)).ToNot(ContainSubstring("enc:v1:key-b:"), "repo %s should not have key-b", name)
			Expect(string(specJSON)).ToNot(ContainSubstring("enc:v1:default:"), "repo %s should not have default", name)

			expectedSecret := fmt.Sprintf("secret-%d", i+1)
			Expect(decryptString(readStoredRepoPassword(db, ctx, orgId, name))).To(Equal(expectedSecret), "repo %s secret should decrypt", name)
		}
	})

	It("When the remaining work cannot be determined it should keep the canaries of retired keys", func() {
		canaries := canarystore.NewCanaryStore(db, log.WithField("pkg", "canary-store"))
		Expect(canaries.Create(ctx, &model.EncryptionCanary{Strategy: "v1", KeyID: "retired", EncryptedValue: []byte("x")})).To(Succeed())
		checkpoints := &unreadableCheckpoint{
			CheckpointStore: checkpointstore.NewCheckpointStore(db, log.WithField("pkg", "checkpoint-store")),
			key:             tasks.EncryptionMigrationCheckpointKey(domain.AuthProviderKind, orgId),
			err:             errors.New("checkpoint is unreadable"),
		}
		migrator := tasks.NewEncryptionMigrator(ctx, db, encryption.GlobalManager(), checkpoints, nil,
			canaryservice.NewServiceHandler(canaries), nil, log)

		// Finish everything except one kind, so that completing it is what triggers the retirement.
		last := tasks.EncryptionMigrationWork{Kind: domain.RepositoryKind, OrgID: orgId}
		work, err := newMigrator().IncompleteWork(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(work).To(ContainElement(last))
		for _, item := range work {
			if item != last {
				runUntilComplete(newMigrator(), item.Kind, item.OrgID)
			}
		}

		runUntilComplete(migrator, last.Kind, last.OrgID)
		_, err = migrator.NeedsMigration(ctx)
		Expect(err).To(MatchError(checkpoints.err))
		_, err = canaries.Get(ctx, "v1", "retired")
		Expect(err).ToNot(HaveOccurred())

		checkpoints.err = nil
		Expect(migrator.NeedsMigration(ctx)).To(BeFalse())
		Expect(tasks.EnqueueEncryptionMigrationIfNeeded(ctx, nil, migrator, log)).To(Succeed())
		_, err = canaries.Get(ctx, "v1", "retired")
		Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
	})

	It("When multiple orgs exist it should migrate each independently", func() {
		orgB := uuid.New()
		organizationStore := organizationstore.NewOrganizationStore(db)
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgB)).To(Succeed())

		seedPlaintextRepository("repo-a", "secret-a")

		var spec domain.RepositorySpec
		Expect(spec.FromGitRepoSpec(domain.GitRepoSpec{
			Url: "https://example.com/repo-b.git",
			HttpConfig: &domain.HttpConfig{
				Username: lo.ToPtr("user"),
				Password: lo.ToPtr("secret-b"),
			},
		})).To(Succeed())
		raw, err := json.Marshal(spec)
		Expect(err).ToNot(HaveOccurred())
		Expect(db.WithContext(ctx).Exec(
			`INSERT INTO repositories (org_id, name, generation, resource_version, created_at, updated_at, spec)
			 VALUES (?, ?, 1, 1, NOW(), NOW(), ?::jsonb)`,
			orgB, "repo-b", string(raw),
		).Error).To(Succeed())

		migrator := newMigrator()
		runUntilComplete(migrator, domain.RepositoryKind, orgId)
		runUntilComplete(migrator, domain.RepositoryKind, orgB)

		for _, item := range []struct {
			org  uuid.UUID
			name string
		}{
			{orgId, "repo-a"},
			{orgB, "repo-b"},
		} {
			var repo model.Repository
			Expect(db.WithContext(ctx).First(&repo, "org_id = ? AND name = ?", item.org, item.name).Error).To(Succeed())
			body, err := json.Marshal(repo.Spec.Data)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(body)).To(ContainSubstring("enc:v1:default:"))
		}
	})
})
