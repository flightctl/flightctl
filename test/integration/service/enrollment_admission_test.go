package service_test

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	icrypto "github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	csrstore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

type countingAdmissionCA struct {
	*icrypto.CAClient
	calls  atomic.Int32
	locked chan struct{}
	resume <-chan struct{}
}

func (ca *countingAdmissionCA) IssueRequestedCertificateAsX509(ctx context.Context, csr *x509.CertificateRequest, expirySeconds int, usage []x509.ExtKeyUsage, opts ...icrypto.CertOption) (*x509.Certificate, error) {
	if ca.calls.Add(1) == 1 && ca.locked != nil {
		close(ca.locked)
		select {
		case <-ca.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(usage) == 1 && usage[0] == x509.ExtKeyUsageClientAuth {
		return ca.IssueRequestedClientCertificate(ctx, csr, expirySeconds, opts...)
	}
	return nil, errors.New("unexpected certificate usage")
}

type ambiguousAdmissionPool struct {
	gorm.ConnPool
	fail *atomic.Bool
}

func (pool ambiguousAdmissionPool) GetDBConn() (*sql.DB, error) {
	return pool.ConnPool.(*sql.DB), nil
}

func (pool ambiguousAdmissionPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := pool.ConnPool.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &ambiguousAdmissionTx{Tx: tx, fail: pool.fail}, nil
}

type ambiguousAdmissionTx struct {
	*sql.Tx
	fail     *atomic.Bool
	admitted bool
}

func (tx *ambiguousAdmissionTx) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	if strings.Contains(query, `INSERT INTO "events"`) {
		tx.admitted = true
	}
	return tx.Tx.QueryContext(ctx, query, args...)
}

func (tx *ambiguousAdmissionTx) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	if strings.Contains(query, `INSERT INTO "events"`) {
		tx.admitted = true
	}
	return tx.Tx.ExecContext(ctx, query, args...)
}

func (tx *ambiguousAdmissionTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.admitted && tx.fail.Swap(false) {
		return errors.New("commit acknowledgement lost")
	}
	return nil
}

var _ = Describe("Enrollment admission", func() {
	var suite *ServiceTestSuite
	var credentialName string
	var requests enrollmentstore.Store
	var policies policystore.Store
	var handler *enrollmentrequest.ServiceHandler
	newHandler := func(database *gorm.DB, publishers ...worker_client.WorkerClient) *enrollmentrequest.ServiceHandler {
		publisher := suite.workerClient
		if len(publishers) != 0 {
			publisher = publishers[0]
		}
		handler, err := enrollmentrequest.NewServiceHandler(enrollmentstore.NewEnrollmentRequestStore(database, suite.Log), suite.DeviceStore, suite.CertificateSigningRequest, suite.caClient, suite.kvStore, events.NewServiceHandler(suite.EventStore, publisher, suite.Log), suite.Log, nil, "", "", suite.EnrollmentHookPolicy, suite.NotifySecretsStore)
		Expect(err).NotTo(HaveOccurred())
		return handler
	}
	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		suite.Ctx = util.WithOrganizationID(suite.Ctx, suite.OrgID)
		credential, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(suite.Ctx, suite.OrgID, CreateTestCSR())
		Expect(status.Code).To(Equal(int32(201)))
		Expect(credential.Status.Certificate).NotTo(BeNil())
		credentialName = *credential.Metadata.Name
		requests = enrollmentstore.NewEnrollmentRequestStore(suite.DB, suite.Log)
		var err error
		policies, err = policystore.NewStore(suite.DB, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		handler = newHandler(suite.DB)
		policy := &domain.EnrollmentApprovalPolicy{Metadata: domain.ObjectMeta{Name: lo.ToPtr("policy")}, Spec: domain.EnrollmentApprovalPolicySpec{CertificateName: credentialName, Enabled: true, MatchExpression: "true", DeviceLabels: map[string]string{"static": "value"}, ApprovalLimit: lo.ToPtr(int32(1))}, Status: &domain.EnrollmentApprovalPolicyStatus{}}
		record, err := model.NewEnrollmentApprovalPolicyFromApiResource(policy)
		Expect(err).NotTo(HaveOccurred())
		record.OrgID = suite.OrgID
		record.ResourceVersion = lo.ToPtr(int64(1))
		record.Generation = lo.ToPtr(int64(1))
		Expect(suite.DB.WithContext(suite.Ctx).Create(record).Error).To(Succeed())
	})
	AfterEach(func() { suite.Teardown() })
	create := func() *domain.EnrollmentRequest {
		request := CreateTestER()
		request.Status = &domain.EnrollmentRequestStatus{EnrollmentCertificateName: &credentialName, Conditions: []domain.Condition{}}
		created, err := requests.Create(suite.Ctx, suite.OrgID, &request)
		Expect(err).NotTo(HaveOccurred())
		return created
	}
	count := func() int64 {
		var policy model.EnrollmentApprovalPolicy
		Expect(suite.DB.WithContext(suite.Ctx).Unscoped().Where("org_id = ? AND name = ?", suite.OrgID, "policy").Take(&policy).Error).To(Succeed())
		return policy.Status.Data.EnrollmentCount
	}
	load := func(name string) *domain.EnrollmentRequest {
		request, err := requests.Get(suite.Ctx, suite.OrgID, name)
		Expect(err).NotTo(HaveOccurred())
		return request
	}
	approvalEvents := func(name string) []domain.Event {
		events, err := suite.EventStore.List(suite.Ctx, suite.OrgID, store.ListParams{Limit: 100})
		Expect(err).NotTo(HaveOccurred())
		return lo.Filter(events.Items, func(event domain.Event, _ int) bool {
			return event.Reason == domain.EventReasonEnrollmentRequestApproved && event.InvolvedObject.Kind == domain.EnrollmentRequestKind && event.InvolvedObject.Name == name
		})
	}
	approvalEvent := func(name string) domain.Event {
		events := approvalEvents(name)
		Expect(events).To(HaveLen(1))
		return events[0]
	}
	replay := func(name string) *domain.EnrollmentRequest {
		ca := &countingAdmissionCA{CAClient: suite.caClient}
		replayHandler, err := enrollmentrequest.NewServiceHandler(requests, suite.DeviceStore, suite.CertificateSigningRequest,
			icrypto.NewCAClient(suite.caClient.Cfg, ca), suite.kvStore, events.NewServiceHandler(suite.EventStore, suite.workerClient, suite.Log),
			suite.Log, nil, "", "", suite.EnrollmentHookPolicy, suite.NotifySecretsStore)
		Expect(err).NotTo(HaveOccurred())
		Expect(replayHandler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		Expect(ca.calls.Load()).To(BeZero())
		return load(name)
	}
	assertRollback := func(name string) {
		Expect(load(name).Status.Certificate).To(BeNil())
		Expect(enrollmentstore.Pending(load(name))).To(BeTrue())
		Expect(count()).To(BeZero())
		var devices int64
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.Device{}).Where("org_id = ? AND name = ?", suite.OrgID, name).Count(&devices).Error).To(Succeed())
		Expect(devices).To(BeZero())
		var events int64
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.Event{}).Where("org_id = ? AND involved_object_name = ?", suite.OrgID, name).Count(&events).Error).To(Succeed())
		Expect(events).To(BeZero())
	}
	It("When the loaded enrollment signer expires it should leave automatic admission pending", func() {
		request := create()
		name := *request.Metadata.Name
		backend, err := icrypto.LoadInternalCA(suite.caClient.Cfg)
		Expect(err).NotTo(HaveOccurred())
		suite.caClient = icrypto.NewCAClient(suite.caClient.Cfg, backend)
		handler = newHandler(suite.DB)
		certificate := backend.GetCABundleX509()[0]
		certificate.NotBefore = time.Now().Add(-2 * time.Hour)
		certificate.NotAfter = time.Now().Add(-time.Hour)
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(MatchError(ContainSubstring("outside its validity period")))
		assertRollback(name)
	})
	DescribeTable("When admission commits before a spec mutation it should preserve the committed result", func(operation string) {
		request := create()
		name := *request.Metadata.Name
		if operation == "approved patch" {
			Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		} else {
			table := "enrollment_requests"
			if operation == "racing replace" {
				table = "devices"
			}
			var admitted atomic.Bool
			Expect(suite.DB.Callback().Query().After("gorm:query").Register("admission_before_mutation", func(tx *gorm.DB) {
				if tx.Statement.Table == table && admitted.CompareAndSwap(false, true) {
					Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())

				}
			})).To(Succeed())
			DeferCleanup(func() { Expect(suite.DB.Callback().Query().Remove("admission_before_mutation")).To(Succeed()) })
		}
		var status domain.Status
		if operation == "racing replace" {
			request.Spec.Csr += "\n"
			request.Metadata.ResourceVersion = nil
			_, status = handler.ReplaceEnrollmentRequest(suite.Ctx, suite.OrgID, name, *request)
		} else {
			var value interface{} = request.Spec.Csr + "\n"
			_, status = handler.PatchEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.PatchRequest{{Op: "replace", Path: "/spec/csr", Value: &value}})
		}
		Expect(status.Code).To(Equal(int32(409)))
		committed := load(name)
		Expect(committed.Status.Certificate).NotTo(BeNil())
		Expect(lo.FromPtr(approvalEvent(name).Metadata.Annotations)).To(HaveKeyWithValue(domain.EventAnnotationEnrollmentPolicyName, "policy"))
		replayed := replay(name)
		Expect(replayed).To(Equal(committed))
		Expect(count()).To(Equal(int64(1)))
	}, Entry("approved patch", "approved patch"), Entry("racing patch", "racing patch"), Entry("racing replace", "racing replace"))
	It("When the approval event expires a repeated event should still avoid signing", func() {
		request := create()
		name := *request.Metadata.Name
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		original := load(name)
		cutoff := lo.FromPtr(approvalEvent(name).Metadata.CreationTimestamp).Add(time.Second)
		_, err := suite.EventStore.DeleteOlderThan(suite.Ctx, cutoff)
		Expect(err).NotTo(HaveOccurred())
		Expect(approvalEvents(name)).To(BeEmpty())
		result := replay(name)
		Expect(result).To(Equal(original))
		Expect(load(name)).To(Equal(original))
		_, err = suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(count()).To(Equal(int64(1)))
		Expect(approvalEvents(name)).To(BeEmpty())
	})
	It("When quota is unlimited it should still count every committed admission", func() {
		Expect(suite.DB.WithContext(suite.Ctx).Exec("UPDATE enrollment_approval_policies SET spec = spec - 'approvalLimit' WHERE org_id = ?", suite.OrgID).Error).To(Succeed())
		for index := 0; index < 2; index++ {
			request := create()
			Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		}
		Expect(count()).To(Equal(int64(2)))
	})
	It("When a deleted device reenrolls it should retain distinct approval events", func() {
		Expect(suite.DB.WithContext(suite.Ctx).Exec("UPDATE enrollment_approval_policies SET spec = spec - 'approvalLimit' WHERE org_id = ?", suite.OrgID).Error).To(Succeed())
		request := create()
		name := *request.Metadata.Name
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		original := approvalEvent(name)
		certificate := load(name).Status.Certificate
		deleted, err := suite.DeviceStore.Delete(suite.Ctx, suite.OrgID, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).NotTo(Equal(uuid.Nil))
		_, err = requests.Create(suite.Ctx, suite.OrgID, &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: &name}, Spec: request.Spec,
			Status: &domain.EnrollmentRequestStatus{EnrollmentCertificateName: &credentialName, Conditions: []domain.Condition{}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		current := load(name)
		Expect(current.Status.Certificate).NotTo(BeNil())
		Expect(current.Status.Certificate).NotTo(Equal(certificate))
		history := approvalEvents(name)
		Expect(history).To(HaveLen(2))
		Expect(history).To(ContainElement(original))
		replayed := replay(name)
		Expect(replayed).To(Equal(current))
		Expect(count()).To(Equal(int64(2)))
	})
	It("When a credential is revoked it should prevent automatic approval", func() {
		request := create()
		credential, status := suite.CertificateSigningRequest.GetCertificateSigningRequest(suite.Ctx, suite.OrgID, credentialName)
		Expect(status.Code).To(Equal(int32(200)))
		credential.Status.Revocation = &domain.EnrollmentCertificateRevocation{RevokedAt: time.Now(), Reason: "test", RevokedBy: "test"}
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.CertificateSigningRequest{}).Where("org_id = ? AND name = ?", suite.OrgID, credentialName).Update("status", model.MakeJSONField(credential.Status)).Error).To(Succeed())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		assertRollback(*request.Metadata.Name)
	})
	It("When a request belongs to a deleted credential with the same name it should not approve it automatically", func() {
		request := CreateTestER()
		request.Status = &domain.EnrollmentRequestStatus{EnrollmentCertificateName: &credentialName, EnrollmentCertificateUid: lo.ToPtr(uuid.NewString()), Conditions: []domain.Condition{}}
		_, err := requests.Create(suite.Ctx, suite.OrgID, &request)
		Expect(err).NotTo(HaveOccurred())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		Expect(domain.FindStatusCondition(load(*request.Metadata.Name).Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending).Reason).To(Equal("EnrollmentCredentialUnavailable"))
		Expect(count()).To(BeZero())
	})
	It("When many policies exist it should bound candidates for the selected credential", func() {
		otherCredential, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(suite.Ctx, suite.OrgID, CreateTestCSR())
		Expect(status.Code).To(Equal(int32(201)))
		records := make([]*model.EnrollmentApprovalPolicy, 0, enrollmentpolicy.MaxCandidates+2)
		for i := range cap(records) {
			policy := &domain.EnrollmentApprovalPolicy{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(fmt.Sprintf("other-%02d", i))},
				Spec: domain.EnrollmentApprovalPolicySpec{
					CertificateName: *otherCredential.Metadata.Name, Enabled: true, MatchExpression: "false",
				},
			}
			record, err := model.NewEnrollmentApprovalPolicyFromApiResource(policy)
			Expect(err).NotTo(HaveOccurred())
			record.OrgID = suite.OrgID
			records = append(records, record)
		}
		Expect(suite.DB.WithContext(suite.Ctx).Create(&records).Error).To(Succeed())

		candidates, err := requests.ListEnabledPolicies(suite.Ctx, suite.OrgID, domain.UIDOf(&otherCredential.Metadata))
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(enrollmentpolicy.MaxCandidates + 1))

		request := create()
		name := *request.Metadata.Name
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		Expect(load(name).Status.Certificate).NotTo(BeNil())
	})
	It("When a committed response is lost it should replay original certificate and provenance without the signer", func() {
		request := create()
		name := *request.Metadata.Name
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		certificate := lo.FromPtr(load(name).Status.Certificate)
		Expect(certificate).NotTo(BeEmpty())
		approvals := approvalEvents(name)
		Expect(approvals).To(HaveLen(1))
		Expect(approvals[0].Actor).To(Equal("service:enrollment-approval-policy"))
		annotations := lo.FromPtr(approvals[0].Metadata.Annotations)
		Expect(annotations).To(HaveKeyWithValue("flightctl.io/enrollment-certificate-name", credentialName))
		Expect(annotations).To(HaveKeyWithValue("flightctl.io/enrollment-policy-name", "policy"))
		Expect(annotations).To(HaveKeyWithValue("flightctl.io/enrollment-policy-resource-version", "1"))
		replayed := replay(name)
		Expect(lo.FromPtr(replayed.Status.Certificate)).To(Equal(certificate))
		Expect(count()).To(Equal(int64(1)))
		Expect(approvalEvents(name)).To(Equal(approvals))
	})
	It("When a stale status follows admission it should preserve the committed certificate and provenance", func() {
		request := create()
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		committed := load(*request.Metadata.Name)
		result, status := handler.ReplaceEnrollmentRequestStatus(suite.Ctx, suite.OrgID, *request.Metadata.Name, *request)
		Expect(status.Code).To(Equal(int32(200)))
		Expect(result.Status.Certificate).To(Equal(committed.Status.Certificate))
		Expect(result.Status.Approval).To(Equal(committed.Status.Approval))
		Expect(load(*request.Metadata.Name).Status).To(Equal(committed.Status))
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		Expect(count()).To(Equal(int64(1)))
	})
	It("When workers contend for the final slot it should commit one device and count once", func() {
		first, second := create(), create()
		var wait sync.WaitGroup
		errorsOut := make(chan error, 12)
		for index := 0; index < 12; index++ {
			name := *first.Metadata.Name
			if index%2 == 0 {
				name = *second.Metadata.Name
			}
			wait.Go(func() { errorsOut <- handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name) })
		}
		wait.Wait()
		close(errorsOut)
		for err := range errorsOut {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(count()).To(Equal(int64(1)))
		var total int64
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.Device{}).Count(&total).Error).To(Succeed())
		Expect(total).To(Equal(int64(1)))
	})
	DescribeTable("When persistence fails it should discard signed bytes and roll back every admission row", func(table, operation string) {
		request := create()
		producer := queues.NewMockQueueProducer(suite.ctrl)
		var publications atomic.Int32
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, []byte, int64) error {
			Expect(load(*request.Metadata.Name).Status.Certificate).NotTo(BeNil())
			Expect(count()).To(Equal(int64(1)))
			var device model.Device
			Expect(suite.DB.WithContext(suite.Ctx).Where("org_id = ? AND name = ?", suite.OrgID, *request.Metadata.Name).Take(&device).Error).To(Succeed())
			publications.Add(1)
			return nil
		}).AnyTimes()
		handler = newHandler(suite.DB, worker_client.NewWorkerClient(producer, suite.Log))
		injected := errors.New("injected persistence failure: " + table)
		var failures atomic.Int32
		fail := func(database *gorm.DB) {
			if database.Statement.Table == table {
				if table == "enrollment_requests" {
					updates, ok := database.Statement.Dest.(map[string]interface{})
					if !ok || updates["status"] == nil {
						return
					}
				}
				if table == "events" {
					var device model.Device
					query := database.Session(&gorm.Session{NewDB: true}).Where("org_id = ? AND name = ?", suite.OrgID, *request.Metadata.Name)
					Expect(query.Take(&device).Error).To(Succeed(), "the admission transaction already inserted the Device")
				}
				failures.Add(1)
				Expect(errors.Is(database.AddError(injected), injected)).To(BeTrue())
			}
		}
		if operation == "create" {
			Expect(suite.DB.Callback().Create().Before("gorm:create").Register("admission_failure", fail)).To(Succeed())
			DeferCleanup(func() { Expect(suite.DB.Callback().Create().Remove("admission_failure")).To(Succeed()) })
		} else {
			Expect(suite.DB.Callback().Update().Before("gorm:update").Register("admission_failure", fail)).To(Succeed())
			DeferCleanup(func() { Expect(suite.DB.Callback().Update().Remove("admission_failure")).To(Succeed()) })
		}
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(MatchError(ContainSubstring(injected.Error())))
		Expect(failures.Load()).To(Equal(int32(1)))
		assertRollback(*request.Metadata.Name)
		Expect(publications.Load()).To(BeZero())
		if operation == "create" {
			Expect(suite.DB.Callback().Create().Remove("admission_failure")).To(Succeed())
		} else {
			Expect(suite.DB.Callback().Update().Remove("admission_failure")).To(Succeed())
		}
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		Expect(count()).To(Equal(int64(1)))
		Expect(publications.Load()).To(BeNumerically(">", 0))
	}, Entry("Device", "devices", "create"), Entry("approval event after Device creation", "events", "create"), Entry("count", "enrollment_approval_policies", "update"), Entry("status", "enrollment_requests", "update"))
	DescribeTable("When signing fails it should leave no admission side effects and allow a corrected retry", func(validCSR bool) {
		request := create()
		originalCSR := request.Spec.Csr
		request.Spec.Csr = "invalid"
		if validCSR {
			request.Spec.Csr = CreateTestER().Spec.Csr
		}
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.EnrollmentRequest{}).Where("org_id = ? AND name = ?", suite.OrgID, *request.Metadata.Name).Update("spec", model.MakeJSONField(request.Spec)).Error).To(Succeed())
		err := handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)
		Expect(err).To(HaveOccurred())
		if validCSR {
			Expect(err).To(MatchError(ContainSubstring("attempt to supply a fake CN")))
		}
		assertRollback(*request.Metadata.Name)
		request.Spec.Csr = originalCSR
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.EnrollmentRequest{}).Where("org_id = ? AND name = ?", suite.OrgID, *request.Metadata.Name).Update("spec", model.MakeJSONField(request.Spec)).Error).To(Succeed())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		Expect(load(*request.Metadata.Name).Status.Certificate).NotTo(BeNil())
		Expect(count()).To(Equal(int64(1)))
	}, Entry("invalid CSR", false), Entry("signer rejects a valid CSR with mismatched identity", true))
	It("When commit acknowledgement is lost it should resolve the committed admission before retry", func() {
		request := create()
		fail := &atomic.Bool{}
		pool := ambiguousAdmissionPool{ConnPool: suite.DB.ConnPool, fail: fail}
		database := suite.DB.Session(&gorm.Session{NewDB: true}).WithContext(suite.Ctx)
		database.Statement.ConnPool = pool
		database.Config.ConnPool = pool
		handler = newHandler(database)
		fail.Store(true)
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(MatchError("commit acknowledgement lost"))
		certificate := load(*request.Metadata.Name).Status.Certificate
		Expect(certificate).NotTo(BeNil())
		result := replay(*request.Metadata.Name)
		Expect(result.Status.Certificate).To(Equal(certificate))
		Expect(approvalEvents(*request.Metadata.Name)).To(HaveLen(1))
		Expect(count()).To(Equal(int64(1)))
	})
	It("When automatic approval wins a race with manual approval it should return a conflict to the manual caller", func() {
		request := create()
		name := *request.Metadata.Name
		ctx, cancel := context.WithTimeout(suite.Ctx, 15*time.Second)
		defer cancel()

		signing := make(chan struct{})
		resume := make(chan struct{})
		signer := &countingAdmissionCA{CAClient: suite.caClient, locked: signing, resume: resume}
		suite.caClient = icrypto.NewCAClient(suite.caClient.Cfg, signer)
		manualHandler := newHandler(suite.DB)
		manualDone := make(chan domain.Status, 1)
		go func() {
			defer close(manualDone)
			_, status := manualHandler.ApproveEnrollmentRequest(ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: true})
			manualDone <- status
		}()
		DeferCleanup(func() {
			cancel()
			Eventually(manualDone).Should(BeClosed())
		})

		Eventually(signing).Should(BeClosed())
		Expect(handler.TryAutoApproveEnrollmentRequest(ctx, suite.OrgID, name)).To(Succeed())
		close(resume)
		var status domain.Status
		Eventually(manualDone).Should(Receive(&status))
		Expect(status.Code).To(Equal(int32(409)))

		current := load(name)
		Expect(current.Status.Certificate).NotTo(BeNil())
		Expect(current.Status.EnrollmentPolicyName).To(HaveValue(Equal("policy")))
		Expect(count()).To(Equal(int64(1)))
		replayed, status := manualHandler.ApproveEnrollmentRequest(ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: true})
		Expect(status.Code).To(Equal(int32(200)))
		Expect(replayed).To(Equal(current.Status.Approval))
		Expect(signer.calls.Load()).To(Equal(int32(1)))
	})
	It("When a manual rejection precedes approval it should require the rejected request's version", func() {
		request := create()
		name := *request.Metadata.Name
		_, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: false})
		Expect(status.Code).To(Equal(int32(200)))
		rejected := load(name)
		Expect(rejected.Status.Certificate).To(BeNil())
		Expect(rejected.Status.Rejection).NotTo(BeNil())
		Expect(enrollmentstore.Pending(rejected)).To(BeFalse())
		_, status = handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: true})
		Expect(status.Code).To(Equal(int32(400)))
		_, status = handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{
			Approved: true, ResourceVersion: rejected.Metadata.ResourceVersion,
		})
		Expect(status.Code).To(Equal(int32(200)))
		Expect(count()).To(BeZero())
		Expect(lo.FromPtr(approvalEvent(name).Metadata.Annotations)).NotTo(HaveKey(domain.EventAnnotationEnrollmentPolicyName))
	})
	It("When an unbound request is manually rejected it should allow an explicit override", func() {
		request := CreateTestER()
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		created, err := requests.Create(suite.Ctx, suite.OrgID, &request)
		Expect(err).NotTo(HaveOccurred())
		name := *created.Metadata.Name

		_, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: false})
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		rejected := load(name)
		Expect(rejected.Status.Rejection).NotTo(BeNil())
		Expect(rejected.Status.EnrollmentCertificateName).To(BeNil())

		approved, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{
			Approved: true, ResourceVersion: rejected.Metadata.ResourceVersion,
		})
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(approved.Approved).To(BeTrue())

		final := load(name)
		Expect(final.Status.Certificate).NotTo(BeNil())
		Expect(final.Status.Rejection).NotTo(BeNil())
		Expect(final.Status.Approval.Approved).To(BeTrue())
	})
	It("When a manually rejected request has no device it should be deletable", func() {
		request := create()
		name := *request.Metadata.Name
		_, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{Approved: false})
		Expect(status.Code).To(Equal(int32(200)), status.Message)

		status = handler.DeleteEnrollmentRequest(suite.Ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		_, status = handler.GetEnrollmentRequest(suite.Ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(404)))
	})
	It("When a request is manually rejected it should keep the rejection across reports and explicit override", func() {
		request := create()
		name := *request.Metadata.Name
		_, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr("Device identity mismatch"),
		})
		Expect(status.Code).To(Equal(int32(200)))

		rejected := load(name)
		Expect(rejected.Status.Rejection).NotTo(BeNil())
		Expect(rejected.Status.Rejection.RejectedBy).To(Equal("test-admin"))
		Expect(rejected.Status.Rejection.Reason).To(Equal("Device identity mismatch"))
		Expect(rejected.Status.Approval.Approved).To(BeFalse())
		Expect(enrollmentstore.Pending(rejected)).To(BeFalse())

		replacement := *rejected
		replacement.Spec.DeviceStatus = lo.ToPtr(domain.NewDeviceStatus())
		updated, status := handler.ReplaceEnrollmentRequest(suite.Ctx, suite.OrgID, name, replacement)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(updated.Status.Rejection).NotTo(BeNil())
		Expect(*updated.Status.Rejection).To(Equal(*rejected.Status.Rejection))
		Expect(updated.Status.Approval.Approved).To(BeFalse())

		current := load(name)
		approved, status := handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.EnrollmentRequestApproval{
			Approved: true, ResourceVersion: current.Metadata.ResourceVersion,
		})
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(approved.Approved).To(BeTrue())
		final := load(name)
		Expect(final.Status.Rejection).NotTo(BeNil())
		Expect(*final.Status.Rejection).To(Equal(*rejected.Status.Rejection))
		Expect(final.Status.Approval.Approved).To(BeTrue())
		Expect(final.Status.Certificate).NotTo(BeNil())
		Expect(domain.FindStatusCondition(final.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)).To(BeNil())

		changedValue := any("changed-after-override")
		_, status = handler.PatchEnrollmentRequest(suite.Ctx, suite.OrgID, name, domain.PatchRequest{{
			Op: "add", Path: "/spec/knownRenderedVersion", Value: changedValue,
		}})
		Expect(status.Code).To(Equal(int32(409)), status.Message)

		Expect(count()).To(BeZero())
	})
	It("When a policy is deleted it should reevaluate pending requests", func() {
		request := create()
		_, err := policies.Delete(suite.Ctx, suite.OrgID, "policy")
		Expect(err).NotTo(HaveOccurred())
		dispatchAdmissionEvent(suite.Ctx, suite, handler, worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentApprovalPolicyKind, Name: "policy"}, Reason: domain.EventReasonResourceDeleted}})
		Expect(domain.FindStatusCondition(load(*request.Metadata.Name).Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending).Reason).To(Equal("NoMatchingPolicy"))
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, uuid.New(), *request.Metadata.Name)).To(Succeed())
		Expect(count()).To(BeZero())
	})
	DescribeTable("When a policy event is replayed it should scan every pending request in its organization", func(reason domain.EventReason) {
		pending := create()
		denied := create()
		_, _, _, err := requests.Mutate(suite.Ctx, suite.OrgID, *denied.Metadata.Name, denied, func(mutation *enrollmentstore.EnrollmentRequestMutation) error {
			domain.SetStatusCondition(&mutation.EnrollmentRequest.Status.Conditions, domain.Condition{Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentCredentialRevokedReason})
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		otherCredential, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(suite.Ctx, suite.OrgID, CreateTestCSR())
		Expect(status.Code).To(Equal(int32(201)))
		otherRequest := CreateTestER()
		otherRequest.Status = &domain.EnrollmentRequestStatus{EnrollmentCertificateName: otherCredential.Metadata.Name}
		other, err := requests.Create(suite.Ctx, suite.OrgID, &otherRequest)
		Expect(err).NotTo(HaveOccurred())
		otherOrg := uuid.New()
		Expect(suite.DB.WithContext(suite.Ctx).Create(&model.Organization{ID: otherOrg, ExternalID: otherOrg.String(), DisplayName: "Other organization"}).Error).To(Succeed())
		otherOrgCtx := util.WithOrganizationID(suite.Ctx, otherOrg)
		foreignRequest := *pending
		foreignRequest.Metadata.ResourceVersion = nil
		foreignRequest.Metadata.CreationTimestamp = nil
		foreignStatus := *pending.Status
		foreignStatus.EnrollmentCertificateUid = nil
		foreignRequest.Status = &foreignStatus
		foreign, err := requests.Create(otherOrgCtx, otherOrg, &foreignRequest)
		Expect(err).NotTo(HaveOccurred())
		var foreignPolicy model.EnrollmentApprovalPolicy
		Expect(suite.DB.WithContext(suite.Ctx).Where("org_id = ? AND name = ?", suite.OrgID, "policy").Take(&foreignPolicy).Error).To(Succeed())
		foreignPolicy.OrgID = otherOrg
		foreignPolicy.UID = uuid.New()
		var foreignCredential model.CertificateSigningRequest
		Expect(suite.DB.WithContext(suite.Ctx).Where("org_id = ? AND name = ?", suite.OrgID, credentialName).Take(&foreignCredential).Error).To(Succeed())
		foreignCredential.OrgID = otherOrg
		foreignCredential.UID = uuid.New()
		foreignPolicy.CertificateUID = &foreignCredential.UID
		Expect(suite.DB.WithContext(otherOrgCtx).Create(&foreignCredential).Error).To(Succeed())
		Expect(suite.DB.WithContext(otherOrgCtx).Create(&foreignPolicy).Error).To(Succeed())
		firstPage, err := requests.PendingNames(suite.Ctx, suite.OrgID, "", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(firstPage).To(HaveLen(1))
		secondPage, err := requests.PendingNames(suite.Ctx, suite.OrgID, firstPage[0], 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondPage).To(HaveLen(1))
		Expect(append(firstPage, secondPage...)).To(ConsistOf(*pending.Metadata.Name, *other.Metadata.Name))
		names, err := requests.PendingNames(suite.Ctx, suite.OrgID, secondPage[0], 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(BeEmpty())
		if reason == domain.EventReasonResourceDeleted {
			_, err := policies.Delete(suite.Ctx, suite.OrgID, "policy")
			Expect(err).NotTo(HaveOccurred())
		}
		if reason == domain.EventReasonResourceUpdated {
			_, _, _, err := policies.Mutate(suite.Ctx, suite.OrgID, "policy", func(m store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				m.Resource().Spec.DeviceLabels = map[string]string{"current": "value"}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		}
		policyEvent := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentApprovalPolicyKind, Name: "policy"}, Reason: reason}
		for range 2 {
			dispatchAdmissionEvent(suite.Ctx, suite, handler, worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: policyEvent})
		}
		if reason == domain.EventReasonResourceDeleted {
			Expect(domain.FindStatusCondition(load(*pending.Metadata.Name).Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending).Reason).To(Equal("NoMatchingPolicy"))
			Expect(count()).To(BeZero())
		} else {
			Expect(load(*pending.Metadata.Name).Status.Certificate).NotTo(BeNil())
			Expect(count()).To(Equal(int64(1)))
		}
		Expect(load(*denied.Metadata.Name).Metadata.ResourceVersion).To(Equal(lo.ToPtr("2")))
		_, status = handler.ApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *denied.Metadata.Name, domain.EnrollmentRequestApproval{Approved: true})
		Expect(status.Code).To(Equal(int32(409)))
		Expect(load(*denied.Metadata.Name).Metadata.ResourceVersion).To(Equal(lo.ToPtr("2")))
		evaluated := load(*other.Metadata.Name)
		Expect(evaluated.Status.Certificate).To(BeNil())
		Expect(domain.FindStatusCondition(evaluated.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)).To(HaveField("Reason", "NoMatchingPolicy"))
		currentForeign, err := requests.Get(otherOrgCtx, otherOrg, *foreign.Metadata.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(currentForeign).To(Equal(foreign))
		var currentForeignPolicy model.EnrollmentApprovalPolicy
		Expect(suite.DB.WithContext(otherOrgCtx).Where("org_id = ? AND name = ?", otherOrg, "policy").Take(&currentForeignPolicy).Error).To(Succeed())
		Expect(currentForeignPolicy.Status.Data.EnrollmentCount).To(BeZero())
		Expect(currentForeignPolicy.ResourceVersion).To(Equal(foreignPolicy.ResourceVersion))
		Expect(currentForeignPolicy.Spec).To(Equal(foreignPolicy.Spec))
		var currentForeignCredential model.CertificateSigningRequest
		Expect(suite.DB.WithContext(otherOrgCtx).Where("org_id = ? AND name = ?", otherOrg, credentialName).Take(&currentForeignCredential).Error).To(Succeed())
		Expect(currentForeignCredential.Status).To(Equal(foreignCredential.Status))
	}, Entry("create", domain.EventReasonResourceCreated), Entry("update", domain.EventReasonResourceUpdated), Entry("delete", domain.EventReasonResourceDeleted))
	DescribeTable("When inputs change during signing it should validate the proposed admission at write time", func(operation string) {
		request := create()
		name := *request.Metadata.Name
		ctx, cancel := context.WithTimeout(suite.Ctx, 15*time.Second)
		defer cancel()
		signing := make(chan struct{})
		resume := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		ca := &countingAdmissionCA{CAClient: suite.caClient, locked: signing, resume: resume}
		suite.caClient = icrypto.NewCAClient(suite.caClient.Cfg, ca)
		handler = newHandler(suite.DB)
		done := make(chan error, 1)
		defer func() {
			release()
			cancel()
			Eventually(done).Should(BeClosed())
		}()
		go func() {
			defer close(done)
			done <- handler.TryAutoApproveEnrollmentRequest(ctx, suite.OrgID, name)
		}()
		Eventually(signing, 5*time.Second).Should(BeClosed())

		switch operation {
		case "create":
			_, _, _, err := policies.Mutate(ctx, suite.OrgID, "new-policy", func(m store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				m.SetResource(&domain.EnrollmentApprovalPolicy{
					Metadata: domain.ObjectMeta{Name: lo.ToPtr("new-policy")},
					Spec:     domain.EnrollmentApprovalPolicySpec{CertificateName: credentialName, Enabled: true, MatchExpression: "true"},
				})
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		case "update":
			_, _, _, err := policies.Mutate(ctx, suite.OrgID, "policy", func(m store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				m.Resource().Spec.DeviceLabels = map[string]string{"revision": "current"}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		case "disable":
			_, _, _, err := policies.Mutate(ctx, suite.OrgID, "policy", func(m store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				m.Resource().Spec.Enabled = false
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		case "delete":
			_, err := policies.Delete(ctx, suite.OrgID, "policy")
			Expect(err).NotTo(HaveOccurred())
		case "revoke":
			credentials := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, suite.cfg.CA.DeviceEnrollmentSignerName)
			_, _, err := credentials.Revoke(ctx, suite.OrgID, credentialName, domain.EnrollmentCertificateRevocation{RevokedAt: time.Now(), Reason: "test", RevokedBy: "test"}, nil)
			Expect(err).NotTo(HaveOccurred())
		case "delete request":
			Expect(handler.DeleteEnrollmentRequest(ctx, suite.OrgID, name).Code).To(Equal(int32(200)))
		}

		release()
		Eventually(done, 5*time.Second).Should(Receive(Succeed()))
		switch operation {
		case "create", "update":
			committed := load(name)
			Expect(committed.Status.Certificate).NotTo(BeNil())
			Expect(count()).To(Equal(int64(1)))
			if operation == "update" {
				Expect(ca.calls.Load()).To(Equal(int32(2)))
				Expect(committed.Status.EnrollmentPolicyResourceVersion).To(Equal(lo.ToPtr("2")))
				device, err := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
				Expect(err).NotTo(HaveOccurred())
				Expect(lo.FromPtr(device.Metadata.Labels)).To(HaveKeyWithValue("revision", "current"))
			} else {
				Expect(ca.calls.Load()).To(Equal(int32(1)))
				Expect(committed.Status.EnrollmentPolicyResourceVersion).To(Equal(lo.ToPtr("1")))
			}
		case "delete request":
			_, err := requests.Get(suite.Ctx, suite.OrgID, name)
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
			Expect(count()).To(BeZero())
			Expect(approvalEvents(name)).To(BeEmpty())
		default:
			assertRollback(name)
		}
	}, Entry("create a second matching policy", "create"), Entry("update the selected policy", "update"),
		Entry("disable the selected policy", "disable"), Entry("delete the selected policy", "delete"),
		Entry("revoke the credential", "revoke"), Entry("delete the request", "delete request"))
	It("When revocation consequences follow admission it should flag the device without changing the committed result", func() {
		request := create()
		name := *request.Metadata.Name
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		committed := load(name)
		pending := create()
		revoked, status := suite.CertificateSigningRequest.RevokeCertificateSigningRequest(suite.Ctx, suite.OrgID, credentialName, domain.EnrollmentCertificateRevocationRequest{Reason: "test"})
		Expect(status.Code).To(Equal(int32(200)))
		changed, status := handler.DenyEnrollmentRequestsForRevokedCredential(suite.Ctx, suite.OrgID, domain.UIDOf(&revoked.Metadata), credentialName, domain.EnrollmentCredentialRevocationBatchSize)
		Expect(status.Code).To(Equal(int32(200)))
		Expect(changed).To(Equal(int64(1)))
		changed, status = suite.Device.FlagDevicesForRevokedEnrollmentCredential(suite.Ctx, suite.OrgID, domain.UIDOf(&revoked.Metadata), domain.EnrollmentCredentialRevocationBatchSize)
		Expect(status.Code).To(Equal(int32(200)))
		Expect(changed).To(Equal(int64(1)))
		device, err := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(domain.IsStatusConditionTrue(device.Status.Conditions, domain.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeTrue())
		Expect(domain.IsStatusConditionTrue(load(*pending.Metadata.Name).Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)).To(BeTrue())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, name)).To(Succeed())
		Expect(load(name)).To(Equal(committed))
		Expect(count()).To(Equal(int64(1)))
	})
	It("When the policy changes before admission it should use the current revision and gates", func() {
		request := create()
		change := func(enabled bool) {
			_, _, _, err := policies.Mutate(suite.Ctx, suite.OrgID, "policy", func(m store.ResourceMutation[domain.EnrollmentApprovalPolicy]) error {
				m.Resource().Spec.Enabled = enabled
				m.Resource().Spec.DeviceLabels = map[string]string{"revision": "current"}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		}
		policyEvent := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentApprovalPolicyKind, Name: "policy"}, Reason: domain.EventReasonResourceUpdated}
		change(false)
		dispatchAdmissionEvent(suite.Ctx, suite, handler, worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: policyEvent})
		Expect(domain.FindStatusCondition(load(*request.Metadata.Name).Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending).Reason).To(Equal("NoMatchingPolicy"))
		assertRollback(*request.Metadata.Name)
		change(true)
		dispatchAdmissionEvent(suite.Ctx, suite, handler, worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: policyEvent})
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		Expect(lo.FromPtr(approvalEvent(*request.Metadata.Name).Metadata.Annotations)).To(HaveKeyWithValue(domain.EventAnnotationEnrollmentPolicyResourceVersion, "3"))
		device, err := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, *request.Metadata.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(lo.FromPtr(device.Metadata.Labels)).To(HaveKeyWithValue("revision", "current"))
		Expect(count()).To(Equal(int64(1)))
	})
	It("When issuance time is in the future it should fail closed", func() {
		request := create()
		Expect(suite.DB.WithContext(suite.Ctx).Exec("UPDATE enrollment_approval_policies SET spec = jsonb_set(spec, '{autoApprovalWindowDays}', '1') WHERE org_id = ?", suite.OrgID).Error).To(Succeed())
		credential, status := suite.CertificateSigningRequest.GetCertificateSigningRequest(suite.Ctx, suite.OrgID, credentialName)
		Expect(status.Code).To(Equal(int32(200)))
		credential.Status.IssuedAt = lo.ToPtr(time.Now().Add(time.Hour))
		Expect(suite.DB.WithContext(suite.Ctx).Model(&model.CertificateSigningRequest{}).Where("org_id = ? AND name = ?", suite.OrgID, credentialName).Update("status", model.MakeJSONField(credential.Status)).Error).To(Succeed())
		Expect(handler.TryAutoApproveEnrollmentRequest(suite.Ctx, suite.OrgID, *request.Metadata.Name)).To(Succeed())
		assertRollback(*request.Metadata.Name)
	})
})
