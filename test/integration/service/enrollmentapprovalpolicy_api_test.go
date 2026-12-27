package service_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	server "github.com/flightctl/flightctl/internal/api/server"
	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/auth"
	"github.com/flightctl/flightctl/internal/auth/authz"
	"github.com/flightctl/flightctl/internal/cli"
	clientconfig "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/identity"
	policyservice "github.com/flightctl/flightctl/internal/service/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	csrstore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/store/model"
	transport "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

type policyAPIValidator struct{}

func (policyAPIValidator) ValidateExpression(context.Context, string) error {
	return nil
}

type rejectingPolicyValidator struct{}

func (rejectingPolicyValidator) ValidateExpression(_ context.Context, expression string) error {
	if expression != "true &&" {
		return nil
	}
	return policyservice.InvalidPolicyError{Message: "spec.matchExpression is invalid", Cause: errors.New("test compiler diagnostic")}
}

type policyAPIAuthorizer struct {
	auth.AuthZMiddleware
	static     *authz.StaticAuthZ
	denyAction string
}

func (authorizer policyAPIAuthorizer) CheckPermission(ctx context.Context, resource, operation string) (bool, error) {
	if resource == "enrollmentapprovalpolicies" && operation == authorizer.denyAction {
		return false, nil
	}
	return authorizer.static.CheckPermission(ctx, resource, operation)
}

type blockedPolicyValidator struct {
	entered chan struct{}
	release <-chan struct{}
}

func (v blockedPolicyValidator) ValidateExpression(ctx context.Context, _ string) error {
	select {
	case v.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-v.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type policyReadRaceKey struct{}
type policyRetryKey struct{}

type policyValidatorFunc func(context.Context, string) error

func (validate policyValidatorFunc) ValidateExpression(ctx context.Context, expr string) error {
	return validate(ctx, expr)
}

func policyWriteAbortProbe(ctx context.Context, suite *ServiceTestSuite, sqlState string) *gorm.DB {
	Expect(sqlState).To(BeElementOf("40001", "40P01", "08006"))
	migrationDB, err := store.InitMigrationDB(suite.cfg, suite.Log)
	Expect(err).NotTo(HaveOccurred())
	ddl := migrationDB.WithContext(store.WithBypassSpanCheck(ctx))
	Expect(ddl.Exec(`CREATE SEQUENCE policy_retry_probe`).Error).To(Succeed())
	Expect(ddl.Exec(`CREATE FUNCTION policy_retry_probe() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('public.policy_retry_probe') = 1 THEN
				RAISE EXCEPTION USING ERRCODE = TG_ARGV[0], MESSAGE = 'fixture rejected the first policy write';
			END IF;
			RETURN NEW;
		END
		$$`).Error).To(Succeed())
	Expect(ddl.Exec(fmt.Sprintf(`CREATE TRIGGER policy_retry_probe BEFORE INSERT OR UPDATE ON enrollment_approval_policies
		FOR EACH ROW EXECUTE FUNCTION policy_retry_probe('%s')`, sqlState)).Error).To(Succeed())
	return ddl
}

func boundedPolicyTest(ctx context.Context) context.Context {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	DeferCleanup(cancel)
	return ctx
}

var _ = Describe("EnrollmentApprovalPolicyAPI", func() {
	var suite *ServiceTestSuite
	createCredential := func(orgID uuid.UUID, name string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		certificate := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, &key.PublicKey, key)
		Expect(err).NotTo(HaveOccurred())
		issued := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		Expect(suite.DB.Create(&model.CertificateSigningRequest{NamedResource: model.NamedResource{OrgID: orgID, Name: name}, Spec: model.MakeJSONField(domain.CertificateSigningRequestSpec{SignerName: suite.cfg.CA.DeviceEnrollmentSignerName}), Status: model.MakeJSONField(domain.CertificateSigningRequestStatus{Certificate: &issued, IssuedAt: lo.ToPtr(time.Now())})}).Error).To(Succeed())
	}
	BeforeEach(func() {
		suite = &ServiceTestSuite{}
		suite.Setup()
		suite.Ctx = util.WithOrganizationID(suite.Ctx, suite.OrgID)
		createCredential(suite.OrgID, "commissioning")
	})
	AfterEach(func() { suite.Teardown() })
	newStore := func() policystore.Store {
		policies, err := policystore.NewStore(suite.DB, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		return policies
	}
	newService := func(policies policystore.Store, validator policyservice.ExpressionValidator) *policyservice.ServiceHandler {
		service, err := policyservice.NewServiceHandler(policies, validator, suite.cfg.CA.DeviceEnrollmentSignerName, nil, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		return service
	}
	makeHandlerWithAuth := func(validator policyservice.ExpressionValidator, authorizer policyAPIAuthorizer) http.Handler {
		policies := newService(newStore(), validator)
		authorizer.static = authz.NewStaticAuthZ(suite.Log)
		handler := transport.NewTransportHandler(nil, suite.CertificateSigningRequest, nil, nil, policies, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, convert.NewConverter(), nil, nil, nil, authorizer)
		router := chi.NewRouter()
		router.Use(auth.CreateAuthZMiddleware(authorizer, suite.Log))
		specification, err := api.GetSpec()
		Expect(err).NotTo(HaveOccurred())
		router.Use(oapimiddleware.OapiRequestValidatorWithOptions(specification, &oapimiddleware.Options{SilenceServersWarning: true}))
		return server.HandlerWithOptions(handler, server.ChiServerOptions{BaseURL: "/api/v1", BaseRouter: router})
	}
	makeHandler := func(validator policyservice.ExpressionValidator) http.Handler {
		return makeHandlerWithAuth(validator, policyAPIAuthorizer{})
	}
	request := func(handler http.Handler, method, path string, body []byte, ctx context.Context) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/v1/enrollmentapprovalpolicies"+path, bytes.NewReader(body)).WithContext(ctx)
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/json-patch+json")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
		handler.ServeHTTP(response, req)
		return response
	}
	policyJSON := []byte(`{"apiVersion":"v1beta1","kind":"EnrollmentApprovalPolicy","metadata":{"name":"west"},"spec":{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{}}}`)
	It("When enabled policies have overlapping CEL expressions it should save each independently", func() {
		validator, err := policyservice.NewCELExpressionValidator()
		Expect(err).NotTo(HaveOccurred())
		handler := makeHandler(validator)
		for _, name := range []string{"west", "backup-west"} {
			var policy api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
			policy.Metadata.Name = lo.ToPtr(name)
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo["architecture"] in ["arm64", "amd64"] && systemInfo.kvm.enabled == true`
			body, err := json.Marshal(policy)
			Expect(err).NotTo(HaveOccurred())
			created := request(handler, http.MethodPost, "", body, suite.Ctx)
			Expect(created.Code).To(Equal(http.StatusCreated), created.Body.String())
			var saved api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(created.Body.Bytes(), &saved)).To(Succeed())
			Expect(saved.Spec).To(Equal(policy.Spec))
		}
	})

	DescribeTable("When a policy write would enable invalid CEL it should reject the expression",
		func(method string, draft bool) {
			validator, err := policyservice.NewCELExpressionValidator()
			Expect(err).NotTo(HaveOccurred())
			handler := makeHandler(validator)
			const invalidExpression = `systemInfo.productSerial.matches("^west")`
			var policy api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
			policy.Spec.Enabled = !draft
			if draft {
				policy.Spec.MatchExpression = invalidExpression
			}

			var saved string
			path := ""
			if method != http.MethodPost {
				seed, err := json.Marshal(policy)
				Expect(err).NotTo(HaveOccurred())
				created := request(handler, http.MethodPost, "", seed, suite.Ctx)
				Expect(created.Code).To(Equal(http.StatusCreated), created.Body.String())
				saved = created.Body.String()
				Expect(json.Unmarshal(created.Body.Bytes(), &policy)).To(Succeed())
				policy.Status = nil
				path = "/west"
			}

			var body []byte
			if method == http.MethodPatch {
				operation := fmt.Sprintf(`{"op":"replace","path":"/spec/matchExpression","value":%q}`, invalidExpression)
				if draft {
					operation = `{"op":"replace","path":"/spec/enabled","value":true}`
				}
				body = fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},%s]`, *policy.Metadata.ResourceVersion, operation)
			} else {
				policy.Spec.MatchExpression = invalidExpression
				body, err = json.Marshal(policy)
				Expect(err).NotTo(HaveOccurred())
			}
			response := request(handler, method, path, body, suite.Ctx)
			Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
			var status api.Status
			Expect(json.Unmarshal(response.Body.Bytes(), &status)).To(Succeed())
			Expect(status.Reason).To(Equal("InvalidPolicy"))
			Expect(status.Message).To(ContainSubstring("spec.matchExpression"))
			Expect(status.Message).To(ContainSubstring("expected boolean literals or field comparisons"))

			retained := request(handler, http.MethodGet, "/west", nil, suite.Ctx)
			if method == http.MethodPost {
				Expect(retained.Code).To(Equal(http.StatusNotFound))
			} else {
				Expect(retained.Code).To(Equal(http.StatusOK), retained.Body.String())
				Expect(retained.Body.String()).To(MatchJSON(saved))
			}
		},
		Entry("When creating an enabled policy", http.MethodPost, false),
		Entry("When replacing an enabled policy", http.MethodPut, false),
		Entry("When patching an enabled policy", http.MethodPatch, false),
		Entry("When enabling a saved draft", http.MethodPatch, true),
	)

	It("When listing policies by certificate name it should return only the bound policies", func() {
		createCredential(suite.OrgID, "other-commissioning")
		handler := makeHandler(policyAPIValidator{})

		for _, policy := range []struct {
			name       string
			credential string
		}{
			{name: "west", credential: "commissioning"},
			{name: "east", credential: "other-commissioning"},
		} {
			var candidate api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &candidate)).To(Succeed())
			candidate.Metadata.Name = lo.ToPtr(policy.name)
			candidate.Spec.CertificateName = policy.credential
			body, err := json.Marshal(candidate)
			Expect(err).NotTo(HaveOccurred())
			created := request(handler, http.MethodPost, "", body, suite.Ctx)
			Expect(created.Code).To(Equal(http.StatusCreated), created.Body.String())
		}

		listed := request(handler, http.MethodGet, "?fieldSelector=spec.certificateName%3Dcommissioning", nil, suite.Ctx)
		Expect(listed.Code).To(Equal(http.StatusOK), listed.Body.String())
		var result api.EnrollmentApprovalPolicyList
		Expect(json.Unmarshal(listed.Body.Bytes(), &result)).To(Succeed())
		Expect(result.Items).To(HaveLen(1))
		Expect(lo.FromPtr(result.Items[0].Metadata.Name)).To(Equal("west"))
	})

	It("When an enrollment credential is revoked it should disable its live policies and preserve accounting", func() {
		policies := newService(newStore(), policyAPIValidator{})
		ctx := suite.Ctx
		var candidate domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &candidate)).To(Succeed())
		candidate.Spec.Enabled = true
		created, status := policies.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, candidate)
		Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
		Expect(suite.DB.WithContext(ctx).Model(&model.EnrollmentApprovalPolicy{}).
			Where("org_id = ? AND name = ?", suite.OrgID, "west").
			UpdateColumn("status", model.MakeJSONField(domain.EnrollmentApprovalPolicyStatus{EnrollmentCount: 9})).Error).To(Succeed())

		_, status = suite.CertificateSigningRequest.RevokeCertificateSigningRequest(ctx, suite.OrgID, "commissioning",
			domain.EnrollmentCertificateRevocationRequest{Reason: "credential retired"})
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)

		current, status := policies.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "west")
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		wantSpec := created.Spec
		wantSpec.Enabled = false
		Expect(current.Spec).To(Equal(wantSpec))
		Expect(current.Status.EnrollmentCount).To(Equal(int64(9)))
		Expect(current.Metadata.Generation).To(HaveValue(Equal(int64(2))))
		Expect(current.Metadata.ResourceVersion).To(HaveValue(Equal("2")))
	})
	It("When a credential is revoked twice it should disable only its live policies in the same tenant", func() {
		policies := newService(newStore(), policyAPIValidator{})
		ctx := suite.Ctx
		otherOrg := uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, suite.OrganizationStore, otherOrg)).To(Succeed())
		createCredential(otherOrg, "commissioning")
		createCredential(suite.OrgID, "other-credential")

		create := func(orgID uuid.UUID, name, credential string, enabled bool) *domain.EnrollmentApprovalPolicy {
			var candidate domain.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &candidate)).To(Succeed())
			candidate.Metadata.Name = lo.ToPtr(name)
			candidate.Spec.CertificateName = credential
			candidate.Spec.MatchExpression = fmt.Sprintf(`spec.deviceStatus.systemInfo.productSerial == %q`, name)
			candidate.Spec.Enabled = enabled
			current, status := policies.CreateEnrollmentApprovalPolicy(ctx, orgID, candidate)
			Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
			return current
		}
		create(suite.OrgID, "west", "commissioning", true)
		create(suite.OrgID, "east", "commissioning", true)
		create(suite.OrgID, "retired", "commissioning", true)
		status := policies.DeleteEnrollmentApprovalPolicy(ctx, suite.OrgID, "retired")
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		draft := create(suite.OrgID, "draft", "commissioning", false)
		otherCredential := create(suite.OrgID, "other-policy", "other-credential", true)
		otherTenant := create(otherOrg, "west", "commissioning", true)

		revoke := func(reason string) *domain.EnrollmentCertificateRevocation {
			csr, status := suite.CertificateSigningRequest.RevokeCertificateSigningRequest(ctx, suite.OrgID, "commissioning",
				domain.EnrollmentCertificateRevocationRequest{Reason: reason})
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			return csr.Status.Revocation
		}
		get := func(orgID uuid.UUID, name string) *domain.EnrollmentApprovalPolicy {
			current, status := policies.GetEnrollmentApprovalPolicy(ctx, orgID, name)
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			return current
		}
		original := revoke("credential retired")
		west, east := get(suite.OrgID, "west"), get(suite.OrgID, "east")
		Expect(west.Spec.Enabled).To(BeFalse())
		Expect(east.Spec.Enabled).To(BeFalse())
		Expect(revoke("repeat")).To(Equal(original))
		Expect(get(suite.OrgID, "west")).To(Equal(west))
		Expect(get(suite.OrgID, "east")).To(Equal(east))
		Expect(get(suite.OrgID, "draft")).To(Equal(draft))
		Expect(get(suite.OrgID, "other-policy")).To(Equal(otherCredential))
		Expect(get(otherOrg, "west")).To(Equal(otherTenant))
		_, status = policies.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "retired")
		Expect(status.Code).To(BeEquivalentTo(http.StatusNotFound), status.Message)
		var retired domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &retired)).To(Succeed())
		retired.Metadata.Name = lo.ToPtr("retired")
		_, status = policies.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, retired)
		Expect(status.Code).To(BeEquivalentTo(http.StatusConflict), status.Message)
	})
	It("When the policy signer is missing the API should report it during service initialization", func() {
		ctx := boundedPolicyTest(suite.Ctx)
		cfg := *suite.cfg
		caConfig := *cfg.CA
		caConfig.DeviceEnrollmentSignerName = ""
		cfg.CA = &caConfig
		kvConfig := *cfg.KV
		kvConfig.Hostname, kvConfig.Port, kvConfig.Password = redisHost, redisPort, redisPassword
		cfg.KV = &kvConfig
		Expect(config.Validate(&cfg)).To(Succeed())
		broker, err := queues.NewRedisProvider(ctx, suite.Log, uuid.NewString(), redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
		Expect(err).NotTo(HaveOccurred())
		defer func() { broker.Stop(); broker.Wait() }()
		apiServer := apiserver.New(suite.Log, &cfg, suite.DB, suite.caClient, nil, broker, nil, nil)
		err = apiServer.Run(ctx)
		Expect(err).To(MatchError("initialize enrollment approval policy service: device enrollment signer name is required"))
		Expect(errors.Unwrap(err)).To(MatchError("device enrollment signer name is required"))
	})
	DescribeTable("When the CLI applies a policy it should preserve ordinary authorization", func(existing bool, denyAction string, limit int, methods []string, wantSuccess, enabled, unavailable bool) {
		manifest := func(cap int) []byte {
			return bytes.Replace(policyJSON, []byte(`"deviceLabels":{}`), fmt.Appendf(nil, `"deviceLabels":{"region":"west"},"approvalLimit":%d,"enabled":%t`, cap, enabled), 1)
		}
		fullAccess := makeHandler(policyAPIValidator{})
		if existing {
			created := request(fullAccess, http.MethodPost, "", manifest(10), suite.Ctx)
			Expect(created.Code).To(Equal(http.StatusCreated), created.Body.String())
		}
		var validator policyservice.ExpressionValidator = policyAPIValidator{}
		if unavailable {
			validator = policyservice.UnavailableExpressionValidator{}
		}
		handler := makeHandlerWithAuth(validator, policyAPIAuthorizer{denyAction: denyAction})
		var actual []string
		var methodsLock sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methodsLock.Lock()
			actual = append(actual, r.Method)
			methodsLock.Unlock()
			ctx := util.WithOrganizationID(r.Context(), suite.OrgID)
			ctx = context.WithValue(ctx, consts.MappedIdentityCtxKey, suite.Ctx.Value(consts.MappedIdentityCtxKey))
			handler.ServeHTTP(w, r.WithContext(ctx))
		}))
		defer srv.Close()
		dir := GinkgoT().TempDir()
		cfg := clientconfig.NewDefault()
		cfg.Service.Server = srv.URL
		Expect(cfg.Persist(filepath.Join(dir, "client.yaml"))).To(Succeed())
		file := filepath.Join(dir, "policy.json")
		Expect(os.WriteFile(file, manifest(limit), 0600)).To(Succeed())
		cmd := cli.NewCmdApply()
		cmd.SetArgs([]string{"--config-dir", dir, "--request-timeout", "5", "-f", file})
		err := cmd.ExecuteContext(suite.Ctx)
		if wantSuccess {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			var denied *cli.APIError
			Expect(errors.As(err, &denied)).To(BeTrue(), "%v", err)
			Expect(denied.Status).NotTo(BeNil())
			Expect(denied.Status.Code).To(Equal(int32(http.StatusForbidden)))
			Expect(denied.Status.Reason).To(Equal(http.StatusText(http.StatusForbidden)))
		}
		methodsLock.Lock()
		observed := append([]string(nil), actual...)
		methodsLock.Unlock()
		Expect(observed).To(Equal(methods))
		saved := request(fullAccess, http.MethodGet, "/west", nil, suite.Ctx)
		if existing || wantSuccess {
			Expect(saved.Code).To(Equal(http.StatusOK), saved.Body.String())
			var policy api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(saved.Body.Bytes(), &policy)).To(Succeed())
			wantLimit := int32(limit)
			if existing && !wantSuccess {
				wantLimit = 10
			}
			Expect(policy.Spec.ApprovalLimit).To(Equal(lo.ToPtr(wantLimit)))
			Expect(policy.Spec.Enabled).To(Equal(enabled))
			if existing && wantSuccess {
				Expect(policy.Metadata.ResourceVersion).To(Equal(lo.ToPtr("2")))
			} else {
				Expect(policy.Metadata.ResourceVersion).To(Equal(lo.ToPtr("1")))
			}
		} else {
			Expect(saved.Code).To(Equal(http.StatusNotFound))
		}
	},
		Entry("When the cap is unchanged it should apply with ordinary permissions", true, "", 10, []string{"POST", "GET", "PUT"}, true, false, false),
		Entry("When the cap changes it should apply with ordinary policy permissions", true, "", 11, []string{"POST", "GET", "PUT"}, true, false, false),
		Entry("When create lacks read permission it should still create", false, "get", 10, []string{"POST"}, true, false, false),
		Entry("When a finite policy is absent it should create with ordinary permissions", false, "", 10, []string{"POST"}, true, false, false),
		Entry("When create is denied it should not attempt to read or update", true, "create", 10, []string{"POST"}, false, false, false),
		Entry("When update is denied it should not write the existing policy", true, "update", 10, []string{"POST", "GET", "PUT"}, false, false, false),
		Entry("When read is denied it should not attempt to update", true, "get", 10, []string{"POST", "GET"}, false, false, false),
		Entry("When compilation is unavailable it should apply an unchanged enabled expression", true, "", 10, []string{"POST", "GET", "PUT"}, true, true, true),
		Entry("When compilation is unavailable it should allow an enabled policy limit change", true, "", 11, []string{"POST", "GET", "PUT"}, true, true, true),
	)
	It("When the cap changes after the PATCH read it should reject the stale request", func() {
		ctx, cancel := context.WithTimeout(suite.Ctx, 10*time.Second)
		defer cancel()
		fullAccess := makeHandler(policyAPIValidator{})
		initial := bytes.Replace(policyJSON, []byte(`"deviceLabels":{}`), []byte(`"deviceLabels":{},"approvalLimit":10`), 1)
		created := request(fullAccess, http.MethodPost, "", initial, ctx)
		Expect(created.Code).To(Equal(http.StatusCreated), created.Body.String())
		var original api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(created.Body.Bytes(), &original)).To(Succeed())
		var fired atomic.Bool
		callbackName := "test:cap_change_between_read_and_lock"
		Expect(suite.DB.Callback().Query().After("gorm:after_query").Register(callbackName, func(query *gorm.DB) {
			if query.Statement.Context.Value(policyReadRaceKey{}) == nil || query.Statement.Table != "enrollment_approval_policies" || query.Error != nil || !fired.CompareAndSwap(false, true) {
				return
			}
			change := fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec/approvalLimit","value":12}]`, *original.Metadata.ResourceVersion)
			competing := request(fullAccess, http.MethodPatch, "/west", change, ctx)
			Expect(competing.Code).To(Equal(http.StatusOK), competing.Body.String())
		})).To(Succeed())
		defer func() { Expect(suite.DB.Callback().Query().Remove(callbackName)).To(Succeed()) }()
		patch := fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec","value":{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{"region":"west"},"approvalLimit":10}}]`, *original.Metadata.ResourceVersion)
		stale := request(makeHandler(policyAPIValidator{}), http.MethodPatch, "/west", patch, context.WithValue(ctx, policyReadRaceKey{}, true))
		Expect(fired.Load()).To(BeTrue())
		Expect(stale.Code).To(Equal(http.StatusConflict), stale.Body.String())
		response := request(fullAccess, http.MethodGet, "/west", nil, ctx)
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var saved api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(response.Body.Bytes(), &saved)).To(Succeed())
		Expect(saved.Spec.ApprovalLimit).To(Equal(lo.ToPtr(int32(12))))
		Expect(saved.Spec.DeviceLabels).To(BeEmpty())
	})
	It("When the generated client clears both optional limits it should send explicit null values", func() {
		handler := makeHandler(policyAPIValidator{})
		initial := bytes.Replace(policyJSON, []byte(`"deviceLabels":{}`), []byte(`"deviceLabels":{},"approvalLimit":10,"autoApprovalWindowDays":3`), 1)
		response := request(handler, http.MethodPost, "", initial, suite.Ctx)
		Expect(response.Code).To(Equal(http.StatusCreated), response.Body.String())
		var policy api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(response.Body.Bytes(), &policy)).To(Succeed())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := util.WithOrganizationID(r.Context(), suite.OrgID)
			ctx = context.WithValue(ctx, consts.MappedIdentityCtxKey, suite.Ctx.Value(consts.MappedIdentityCtxKey))
			handler.ServeHTTP(w, r.WithContext(ctx))
		}))
		DeferCleanup(srv.Close)
		client, err := apiclient.NewClientWithResponses(srv.URL + "/api/v1")
		Expect(err).NotTo(HaveOccurred())
		patch := api.EnrollmentApprovalPolicyPatchRequest{
			{Op: "test", Path: "/metadata/resourceVersion", Value: fmt.Appendf(nil, "%q", *policy.Metadata.ResourceVersion)},
			{Op: "replace", Path: "/spec/approvalLimit", Value: nil},
			{Op: "replace", Path: "/spec/autoApprovalWindowDays", Value: json.RawMessage("null")},
		}
		missing, err := client.PatchEnrollmentApprovalPolicyWithApplicationJSONPatchPlusJSONBodyWithResponse(suite.Ctx, "west", patch)
		Expect(err).NotTo(HaveOccurred())
		Expect(missing.StatusCode()).To(Equal(http.StatusBadRequest), string(missing.Body))
		Expect(missing.JSON400.Message).To(ContainSubstring("patch value is required"))
		patch[1].Value = json.RawMessage("null")
		patched, err := client.PatchEnrollmentApprovalPolicyWithApplicationJSONPatchPlusJSONBodyWithResponse(suite.Ctx, "west", patch)
		Expect(err).NotTo(HaveOccurred())
		Expect(patched.StatusCode()).To(Equal(http.StatusOK), string(patched.Body))
		Expect(patched.JSON200.Spec.ApprovalLimit).To(BeNil())
		Expect(patched.JSON200.Spec.AutoApprovalWindowDays).To(BeNil())
		saved, err := client.GetEnrollmentApprovalPolicyWithResponse(suite.Ctx, "west")
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.StatusCode()).To(Equal(http.StatusOK))
		Expect(saved.JSON200.Spec).To(Equal(patched.JSON200.Spec))
	})
	DescribeTable("When PostgreSQL rejects a policy insert it should retry only known aborts without an outer transaction", func(sqlState string, wantStatus int, wantAttempts int64) {
		ctx := boundedPolicyTest(suite.Ctx)
		marked := context.WithValue(ctx, policyRetryKey{}, true)
		policies := newStore()
		ddl := policyWriteAbortProbe(ctx, suite, sqlState)
		defer testdb.CloseDB(ddl)

		var observed []string
		observer := "test:policy_insert_error"
		Expect(suite.DB.Callback().Create().After("gorm:create").Register(observer, func(write *gorm.DB) {
			var pgErr *pgconn.PgError
			if write.Statement.Context.Value(policyRetryKey{}) != nil && write.Statement.Table == "enrollment_approval_policies" && errors.As(write.Error, &pgErr) {
				observed = append(observed, pgErr.Code)
			}
		})).To(Succeed())
		defer func() { Expect(suite.DB.Callback().Create().Remove(observer)).To(Succeed()) }()

		var validationInTx []bool
		validator := policyValidatorFunc(func(ctx context.Context, _ string) error {
			validationInTx = append(validationInTx, store.InTransaction(ctx))
			return nil
		})
		eventService := events.NewMockService(gomock.NewController(GinkgoT()))
		if wantStatus == http.StatusCreated {
			eventService.EXPECT().CreateEvent(gomock.Any(), suite.OrgID, gomock.Any()).Do(func(_ context.Context, orgID uuid.UUID, _ *domain.Event) {
				saved, err := policies.Get(ctx, orgID, "west")
				Expect(err).NotTo(HaveOccurred())
				Expect(saved.Metadata.ResourceVersion).To(Equal(lo.ToPtr("1")))
			}).Times(1)
		}
		service, err := policyservice.NewServiceHandler(policies, validator, suite.cfg.CA.DeviceEnrollmentSignerName, eventService, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		var policy domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
		policy.Spec.Enabled = true
		result, status := service.CreateEnrollmentApprovalPolicy(marked, suite.OrgID, policy)
		Expect(status.Code).To(Equal(int32(wantStatus)), status.Message)

		var attempts int64
		Expect(ddl.Raw(`SELECT last_value FROM policy_retry_probe`).Scan(&attempts).Error).To(Succeed())
		Expect(observed).To(Equal([]string{sqlState}))
		Expect(attempts).To(Equal(wantAttempts))
		_, _ = fmt.Fprintf(GinkgoWriter, "Policy insert: SQLSTATE=%v attempts=%d validation in store transaction=%v HTTP=%d\n", observed, attempts, validationInTx, status.Code)
		Expect(validationInTx).To(Equal([]bool{false}))
		if wantStatus == http.StatusCreated {
			Expect(result.Status.EnrollmentCount).To(BeZero())
			Expect(result.Metadata.ResourceVersion).To(Equal(lo.ToPtr("1")))
		} else {
			Expect(result).To(BeNil())
			_, err := policies.Get(ctx, suite.OrgID, "west")
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		}
	},
		Entry("When serialization fails it should retry the insert once", "40001", http.StatusCreated, int64(2)),
		Entry("When PostgreSQL reports a deadlock it should retry the insert once", "40P01", http.StatusCreated, int64(2)),
		Entry("When PostgreSQL reports a connection failure it should leave the write unreplayed", "08006", http.StatusInternalServerError, int64(1)),
	)
	DescribeTable("When PostgreSQL aborts a policy update it should preserve transaction ownership", func(sqlState string, callerOwned, interveningWrite bool) {
		ctx := boundedPolicyTest(suite.Ctx)
		marked := context.WithValue(ctx, policyRetryKey{}, true)
		policies := newStore()
		initial := newService(policies, policyAPIValidator{})
		var policy domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
		created, status := initial.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, policy)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
		ddl := policyWriteAbortProbe(ctx, suite, sqlState)
		defer testdb.CloseDB(ddl)
		eventService := events.NewMockService(gomock.NewController(GinkgoT()))
		if !callerOwned && !interveningWrite {
			eventService.EXPECT().CreateEvent(gomock.Any(), suite.OrgID, gomock.Any()).Do(func(_ context.Context, orgID uuid.UUID, _ *domain.Event) {
				saved, err := policies.Get(ctx, orgID, "west")
				Expect(err).NotTo(HaveOccurred())
				Expect(*saved.Metadata.ResourceVersion).To(Equal("2"), "the event observes the committed update")
			}).Times(1)
		}
		var observed []string
		var transactions []int64
		errorObserver := "test:policy_update_error"
		Expect(suite.DB.Callback().Update().After("gorm:update").Register(errorObserver, func(write *gorm.DB) {
			var pgErr *pgconn.PgError
			if write.Statement.Context.Value(policyRetryKey{}) != nil && write.Statement.Table == "enrollment_approval_policies" && errors.As(write.Error, &pgErr) {
				observed = append(observed, pgErr.Code)
			}
		})).To(Succeed())
		defer func() { Expect(suite.DB.Callback().Update().Remove(errorObserver)).To(Succeed()) }()
		readObserver := "test:policy_transaction_attempt"
		Expect(suite.DB.Callback().Query().Before("gorm:query").Register(readObserver, func(query *gorm.DB) {
			if query.Statement.Context.Value(policyRetryKey{}) == nil || query.Statement.Table != "enrollment_approval_policies" || !query.Statement.Unscoped {
				return
			}
			_, inTx := query.Statement.ConnPool.(gorm.TxCommitter)
			Expect(inTx).To(Equal(callerOwned))
			var transaction int64
			Expect(query.Session(&gorm.Session{NewDB: true}).Raw("SELECT txid_current()").Scan(&transaction).Error).To(Succeed())
			transactions = append(transactions, transaction)
			if len(transactions) == 2 && interveningWrite {
				competitor := policy
				competitor.Metadata.Labels = lo.ToPtr(map[string]string{"edited": "competitor"})
				_, status := initial.ReplaceEnrollmentApprovalPolicy(ctx, suite.OrgID, "west", competitor)
				Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			}
		})).To(Succeed())
		defer func() { Expect(suite.DB.Callback().Query().Remove(readObserver)).To(Succeed()) }()
		var validationInTx []bool
		validator := policyValidatorFunc(func(ctx context.Context, _ string) error {
			validationInTx = append(validationInTx, store.InTransaction(ctx))
			return nil
		})
		service, err := policyservice.NewServiceHandler(policies, validator, suite.cfg.CA.DeviceEnrollmentSignerName, eventService, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		policy.Metadata.ResourceVersion = created.Metadata.ResourceVersion
		policy.Metadata.Labels = lo.ToPtr(map[string]string{"edited": "true"})
		policy.Spec.Enabled = true
		if !callerOwned {
			_, status = service.ReplaceEnrollmentApprovalPolicy(marked, suite.OrgID, "west", policy)
			if interveningWrite {
				Expect(status.Code).To(Equal(int32(http.StatusConflict)), status.Message)
				Expect(status.Reason).To(Equal("ResourceVersionConflict"))
			} else {
				Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			}
			Expect(transactions).To(HaveLen(2))
			Expect(transactions[1]).NotTo(Equal(transactions[0]))
		} else {
			rollback := errors.New("caller rolls back")
			Expect(store.WithTransaction(marked, suite.DB, func(txCtx context.Context) error {
				_, status = service.ReplaceEnrollmentApprovalPolicy(txCtx, suite.OrgID, "west", policy)
				Expect(status.Code).To(Equal(int32(http.StatusInternalServerError)), status.Message)
				err := store.DB(txCtx, suite.DB).Exec("SELECT 1").Error
				var pgErr *pgconn.PgError
				Expect(errors.As(err, &pgErr)).To(BeTrue())
				Expect(pgErr.Code).To(Equal("25P02"))
				return rollback
			})).To(MatchError(rollback))
			Expect(transactions).To(HaveLen(1))
		}
		Expect(observed).To(Equal([]string{sqlState}))
		if !callerOwned && !interveningWrite {
			Expect(validationInTx).To(Equal([]bool{false, false}))
		} else {
			Expect(validationInTx).To(Equal([]bool{callerOwned}))
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "Policy update: SQLSTATE=%v transaction IDs=%v validation in store transaction=%v HTTP=%d\n", observed, transactions, validationInTx, status.Code)
		saved, err := policies.Get(ctx, suite.OrgID, "west")
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.Status.EnrollmentCount).To(BeZero())
		var attempts int
		Expect(ddl.Raw(`SELECT last_value FROM policy_retry_probe`).Scan(&attempts).Error).To(Succeed())
		if !callerOwned {
			Expect(attempts).To(Equal(2))
			Expect(*saved.Metadata.ResourceVersion).To(Equal("2"))
			label := "true"
			if interveningWrite {
				label = "competitor"
			}
			Expect(*saved.Metadata.Labels).To(HaveKeyWithValue("edited", label))
		} else {
			Expect(attempts).To(Equal(1))
			Expect(saved).To(Equal(created))
		}
	},
		Entry("When an update aborts it should retry and publish one event", "40001", false, false),
		Entry("When a different write commits before the retry it should reject the original version", "40001", false, true),
		Entry("When the caller owns the transaction it should return the abort without replay", "40001", true, false),
		Entry("When an update deadlocks it should retry from fresh state", "40P01", false, false),
		Entry("When a different write commits after a deadlock it should reject the original version", "40P01", false, true),
		Entry("When a caller-owned attempt deadlocks it should leave rollback to the caller", "40P01", true, false),
	)
	DescribeTable("When nullable policy values are patched it should preserve the API contract", func(field, op, value, version string, want int) {
		ctx, cancel := context.WithTimeout(suite.Ctx, 15*time.Second)
		defer cancel()
		privileged := makeHandler(policyAPIValidator{})
		var initial api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &initial)).To(Succeed())
		initial.Spec.ApprovalLimit = lo.ToPtr(int32(5))
		initial.Spec.AutoApprovalWindowDays = lo.ToPtr(int32(2))
		initial.Spec.Enabled, initial.Spec.RequireTPMVerification = true, true
		body, err := json.Marshal(initial)
		Expect(err).NotTo(HaveOccurred())
		created := request(privileged, http.MethodPost, "", body, ctx)
		Expect(created.Code).To(Equal(201), created.Body.String())
		Expect(suite.DB.WithContext(ctx).Model(&model.EnrollmentApprovalPolicy{}).Where("org_id = ? AND name = ?", suite.OrgID, "west").UpdateColumn("status", model.MakeJSONField(domain.EnrollmentApprovalPolicyStatus{EnrollmentCount: math.MaxInt64})).Error).To(Succeed())
		before := request(privileged, http.MethodGet, "/west", nil, ctx)
		Expect(before.Code).To(Equal(200))
		var current api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(before.Body.Bytes(), &current)).To(Succeed())
		if version == "current" {
			version = *current.Metadata.ResourceVersion
		}
		prefix := ""
		if version != "missing" {
			prefix = fmt.Sprintf(`{"op":"test","path":"/metadata/resourceVersion","value":%q},`, version)
		}
		path := "/spec/" + field
		if field == "spec" {
			path = "/spec"
		}
		valueField := ""
		if value != "missing" {
			valueField = `,"value":` + value
		}
		body = []byte(fmt.Sprintf(`[%s{"op":%q,"path":%q%s}]`, prefix, op, path, valueField))
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json-patch+json")
		response := httptest.NewRecorder()
		makeHandler(policyAPIValidator{}).ServeHTTP(response, req)
		Expect(response.Code).To(Equal(want), response.Body.String())
		after := request(privileged, http.MethodGet, "/west", nil, ctx)
		Expect(after.Code).To(Equal(200))
		if want != 200 {
			if want == 400 {
				var failure api.Status
				Expect(json.Unmarshal(response.Body.Bytes(), &failure)).To(Succeed())
				Expect(failure.Reason).To(Equal("Bad Request"))
			}
			Expect(after.Body.String()).To(MatchJSON(before.Body.String()))
			return
		}
		var saved api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(after.Body.Bytes(), &saved)).To(Succeed())
		Expect(response.Body.String()).To(MatchJSON(after.Body.String()))
		Expect(saved.Status.EnrollmentCount).To(Equal(int64(math.MaxInt64)))
		Expect(saved.Metadata.ResourceVersion).NotTo(Equal(current.Metadata.ResourceVersion))
		if field == "spec" {
			Expect(saved.Spec.ApprovalLimit).To(BeNil())
			Expect(saved.Spec.AutoApprovalWindowDays).To(BeNil())
		} else if field == "approvalLimit" {
			if value == "null" || op == "remove" {
				Expect(saved.Spec.ApprovalLimit).To(BeNil())
			} else {
				Expect(fmt.Sprint(*saved.Spec.ApprovalLimit)).To(Equal(value))
			}
			Expect(saved.Spec.AutoApprovalWindowDays).To(Equal(current.Spec.AutoApprovalWindowDays))
		} else {
			if value == "null" || op == "remove" {
				Expect(saved.Spec.AutoApprovalWindowDays).To(BeNil())
			} else {
				Expect(fmt.Sprint(*saved.Spec.AutoApprovalWindowDays)).To(Equal(value))
			}
			Expect(saved.Spec.ApprovalLimit).To(Equal(current.Spec.ApprovalLimit))
		}
	},
		Entry("When replacing the limit with null it should clear it", "approvalLimit", "replace", "null", "current", 200),
		Entry("When adding a null limit it should clear it", "approvalLimit", "add", "null", "current", 200),
		Entry("When removing the limit it should clear it", "approvalLimit", "remove", "missing", "current", 200),
		Entry("When replacing the window with null it should clear it with ordinary policy permission", "autoApprovalWindowDays", "replace", "null", "current", 200),
		Entry("When adding a null window it should clear it", "autoApprovalWindowDays", "add", "null", "current", 200),
		Entry("When removing the window it should clear it", "autoApprovalWindowDays", "remove", "missing", "current", 200),
		Entry("When a limit value is missing it should reject", "approvalLimit", "replace", "missing", "current", 400),
		Entry("When a window value is missing it should reject", "autoApprovalWindowDays", "add", "missing", "current", 400),
		Entry("When a test value is missing it should reject", "approvalLimit", "test", "missing", "current", 400),
		Entry("When an unknown policy field is patched it should reject the request", "unknownLimit", "replace", "null", "current", 400),
		Entry("When replacing the whole spec it should allow clearing the limit", "spec", "replace", `{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{},"approvalLimit":null}`, "current", 200),
		Entry("When the version is stale it should preserve both limits", "approvalLimit", "replace", "null", "0", 409),
		Entry("When the version is missing it should preserve both limits", "autoApprovalWindowDays", "replace", "null", "missing", 409),
		Entry("When the limit becomes zero it should remain explicit", "approvalLimit", "replace", "0", "current", 200),
		Entry("When the limit becomes maximal it should remain exact", "approvalLimit", "replace", "2147483647", "current", 200),
		Entry("When the limit is negative it should reject", "approvalLimit", "replace", "-1", "current", 400),
		Entry("When the limit overflows it should reject", "approvalLimit", "replace", "2147483648", "current", 400),
		Entry("When the limit is fractional it should reject", "approvalLimit", "replace", "0.5", "current", 400),
		Entry("When the limit is a string it should reject", "approvalLimit", "replace", `"1"`, "current", 400),
		Entry("When the window becomes maximal it should remain exact", "autoApprovalWindowDays", "replace", "106751", "current", 200),
		Entry("When the window is zero it should reject", "autoApprovalWindowDays", "replace", "0", "current", 400),
		Entry("When the window overflows it should reject", "autoApprovalWindowDays", "replace", "106752", "current", 400),
		Entry("When the window is a string it should reject", "autoApprovalWindowDays", "replace", `"2"`, "current", 400),
		Entry("When enabled is null in a whole spec it should reject before coercion", "spec", "replace", `{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{},"enabled":null}`, "current", 400),
		Entry("When TPM is null in a whole spec it should reject before coercion", "spec", "replace", `{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{},"requireTPMVerification":null}`, "current", 400),
		Entry("When both limits are null in a whole spec it should clear them", "spec", "replace", `{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{},"approvalLimit":null,"autoApprovalWindowDays":null}`, "current", 200),
		Entry("When a whole spec is null it should reject", "spec", "replace", "null", "current", 400),
		Entry("When a label value is null it should reject before coercion", "deviceLabels", "replace", `{"region":null}`, "current", 400),
		Entry("When a label key is null it should reject before coercion", "allowedIncomingLabels", "replace", `[null]`, "current", 400),
		Entry("When a finite limit is tested against null it should fail with ordinary policy permission", "approvalLimit", "test", "null", "current", 400),
	)
	It("When nullable values are tested after clearing it should retain explicit null through serialization", func() {
		ctx, cancel := context.WithTimeout(suite.Ctx, 15*time.Second)
		defer cancel()
		handler := makeHandler(policyAPIValidator{})
		created := request(handler, http.MethodPost, "", policyJSON, ctx)
		Expect(created.Code).To(Equal(201), created.Body.String())
		var policy api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(created.Body.Bytes(), &policy)).To(Succeed())
		patch := fmt.Sprintf(`[{"op":"test","path":"/metadata/resourceVersion","value":%q},
			{"op":"add","path":"/spec/approvalLimit","value":null},
			{"op":"test","path":"/spec/approvalLimit","value":null},
			{"op":"add","path":"/spec/autoApprovalWindowDays","value":null},
			{"op":"test","path":"/spec/autoApprovalWindowDays","value":null},
			{"op":"remove","path":"/spec/autoApprovalWindowDays"}]`, *policy.Metadata.ResourceVersion)
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader([]byte(patch))).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json-patch+json")
		updated := httptest.NewRecorder()
		handler.ServeHTTP(updated, req)
		Expect(updated.Code).To(Equal(200), updated.Body.String())
		fetched := request(handler, http.MethodGet, "/west", nil, ctx)
		Expect(fetched.Code).To(Equal(200))
		Expect(fetched.Body.String()).To(MatchJSON(updated.Body.String()))
		Expect(json.Unmarshal(fetched.Body.Bytes(), &policy)).To(Succeed())
		Expect(policy.Spec.ApprovalLimit).To(BeNil())
		Expect(policy.Spec.AutoApprovalWindowDays).To(BeNil())
		Expect(policy.Status.EnrollmentCount).To(BeZero())
	})
	DescribeTable("When revocation commits while expression validation waits it should reject policy activation", func(update bool) {
		ctx, cancel := context.WithTimeout(suite.Ctx, 10*time.Second)
		defer cancel()
		entered, release := make(chan struct{}, 1), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		policies := newStore()
		service := newService(policies, blockedPolicyValidator{entered, release})
		var policy domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
		if update {
			draft, status := service.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, policy)
			Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
			policy.Metadata.ResourceVersion = draft.Metadata.ResourceVersion
		}
		policy.Spec.Enabled = true
		written, writeDone := make(chan domain.Status, 1), make(chan struct{})
		go func() {
			defer close(writeDone)
			if update {
				_, status := service.ReplaceEnrollmentApprovalPolicy(ctx, suite.OrgID, "west", policy)
				written <- status
				return
			}
			_, status := service.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, policy)
			written <- status
		}()
		defer func() { cancel(); unblock(); Eventually(writeDone, 5*time.Second).Should(BeClosed()) }()
		Eventually(entered, 5*time.Second).Should(Receive())
		revoked, revokeDone := make(chan domain.Status, 1), make(chan struct{})
		go func() {
			defer close(revokeDone)
			_, status := suite.CertificateSigningRequest.RevokeCertificateSigningRequest(ctx, suite.OrgID, "commissioning",
				domain.EnrollmentCertificateRevocationRequest{Reason: "credential retired"})
			revoked <- status
		}()
		defer func() { cancel(); unblock(); Eventually(revokeDone, 5*time.Second).Should(BeClosed()) }()
		var status domain.Status
		Eventually(revoked, 5*time.Second).Should(Receive(&status))
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		unblock()
		Eventually(written, 5*time.Second).Should(Receive(&status))
		Expect(status.Code).To(BeEquivalentTo(http.StatusBadRequest), status.Message)
		Expect(status.Message).To(ContainSubstring("unrevoked"))
		current, status := service.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "west")
		if update {
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			Expect(current.Spec.Enabled).To(BeFalse())
			Expect(current.Metadata.ResourceVersion).To(Equal(policy.Metadata.ResourceVersion))
		} else {
			Expect(status.Code).To(BeEquivalentTo(http.StatusNotFound), status.Message)
		}
	},
		Entry("When creating an enabled policy", false),
		Entry("When enabling a draft", true),
	)
	It("When revocation overlaps an enabled policy insert it should disable the committed policy", func() {
		validator, err := policyservice.NewCELExpressionValidator()
		Expect(err).NotTo(HaveOccurred())
		service := newService(newStore(), validator)
		var policy domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
		policy.Spec.Enabled = true

		ctx, cancel := context.WithTimeout(suite.Ctx, 15*time.Second)
		startRevocation, revocationDone := make(chan struct{}), make(chan struct{})
		var revocationStatus domain.Status
		go func() {
			defer close(revocationDone)
			select {
			case <-startRevocation:
			case <-ctx.Done():
				return
			}
			_, revocationStatus = suite.CertificateSigningRequest.RevokeCertificateSigningRequest(ctx, suite.OrgID, "commissioning",
				domain.EnrollmentCertificateRevocationRequest{Reason: "credential retired"})
		}()
		defer func() {
			cancel()
			Eventually(revocationDone, 5*time.Second).Should(BeClosed())
		}()

		Expect(store.WithTransaction(ctx, suite.DB, func(txCtx context.Context) error {
			var writerPID int
			Expect(store.DB(txCtx, suite.DB).Raw("SELECT pg_backend_pid()").Scan(&writerPID).Error).To(Succeed())
			_, status := service.CreateEnrollmentApprovalPolicy(txCtx, suite.OrgID, policy)
			Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
			close(startRevocation)

			// Let the insert commit once revocation blocks on the writer or finishes.
			Eventually(func(g Gomega) {
				select {
				case <-revocationDone:
					return
				default:
				}
				var blocked bool
				g.Expect(suite.DB.WithContext(ctx).Raw(`SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND ? = ANY(pg_blocking_pids(pid))
				)`, writerPID).Scan(&blocked).Error).To(Succeed())
				g.Expect(blocked).To(BeTrue())
			}, 5*time.Second).Should(Succeed())
			return nil
		})).To(Succeed())

		Eventually(revocationDone, 5*time.Second).Should(BeClosed())
		Expect(revocationStatus.Code).To(BeEquivalentTo(http.StatusOK), revocationStatus.Message)
		current, status := service.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "west")
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		Expect(current.Spec.Enabled).To(BeFalse())
	})
	It("When accounting changes after policy load it should preserve the count and reject a stale write", func() {
		ctx, cancel := context.WithTimeout(suite.Ctx, 10*time.Second)
		defer cancel()
		policies := newStore()
		service := newService(policies, policyAPIValidator{})
		var policy domain.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
		current, status := service.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, policy)
		Expect(status.Code).To(Equal(int32(201)))
		var loads int
		callbackName := "test:accounting_after_policy_load"
		Expect(suite.DB.Callback().Query().After("gorm:after_query").Register(callbackName, func(query *gorm.DB) {
			if query.Statement.Context.Value(policyReadRaceKey{}) == nil || query.Statement.Table != "enrollment_approval_policies" || !query.Statement.Unscoped || query.Error != nil {
				return
			}
			loads++
			if loads == 1 {
				Expect(suite.DB.WithContext(ctx).Model(&model.EnrollmentApprovalPolicy{}).Where("org_id = ? AND name = ?", suite.OrgID, "west").
					Updates(map[string]interface{}{"status": model.MakeJSONField(domain.EnrollmentApprovalPolicyStatus{EnrollmentCount: math.MaxInt64}), "resource_version": 2}).Error).To(Succeed())
			}
		})).To(Succeed())
		defer func() { Expect(suite.DB.Callback().Query().Remove(callbackName)).To(Succeed()) }()
		current.Status = nil
		current.Spec.Enabled = true
		_, status = service.ReplaceEnrollmentApprovalPolicy(context.WithValue(ctx, policyReadRaceKey{}, true), suite.OrgID, "west", *current)
		Expect(loads).To(Equal(2))
		Expect(status.Code).To(Equal(int32(409)), status.Message)
		Expect(status.Reason).To(Equal("ResourceVersionConflict"))
		preserved, err := policies.Get(ctx, suite.OrgID, "west")
		Expect(err).NotTo(HaveOccurred())
		Expect(preserved.Status.EnrollmentCount).To(Equal(int64(math.MaxInt64)))
		Expect(preserved.Metadata.ResourceVersion).To(Equal(lo.ToPtr("2")))
		Expect(preserved.Spec.Enabled).To(BeFalse())
	})
	for _, method := range []string{"PUT", "PATCH"} {
		It("When deletion races "+method+" after its initial read it should report the policy missing", func() {
			ctx, cancel := context.WithTimeout(suite.Ctx, 10*time.Second)
			defer cancel()
			policies := newStore()
			service := newService(policies, policyAPIValidator{})
			var policy domain.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
			current, status := service.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, policy)
			Expect(status.Code).To(Equal(int32(201)))
			var fired atomic.Bool
			callbackName := "test:policy_delete_between_read_and_lock"
			Expect(suite.DB.Callback().Query().After("gorm:after_query").Register(callbackName, func(query *gorm.DB) {
				if query.Statement.Context.Value(policyReadRaceKey{}) == nil || query.Statement.Table != "enrollment_approval_policies" || query.Error != nil || !fired.CompareAndSwap(false, true) {
					return
				}
				Expect(policies.WithTransaction(ctx, func(txCtx context.Context) error {
					return policies.Delete(txCtx, suite.OrgID, "west")
				})).To(Succeed())
			})).To(Succeed())
			defer func() { Expect(suite.DB.Callback().Query().Remove(callbackName)).To(Succeed()) }()
			marked := context.WithValue(ctx, policyReadRaceKey{}, true)
			if method == "PUT" {
				current.Status = nil
				_, status = service.ReplaceEnrollmentApprovalPolicy(marked, suite.OrgID, "west", *current)
			} else {
				_, status = service.PatchEnrollmentApprovalPolicy(marked, suite.OrgID, "west", domain.PatchRequest{{Op: "test", Path: "/metadata/resourceVersion", Value: *current.Metadata.ResourceVersion}, {Op: "replace", Path: "/spec/enabled", Value: true}})
			}
			Expect(fired.Load()).To(BeTrue())
			Expect(status.Code).To(Equal(int32(404)), status.Message)
		})
	}

	for _, field := range []string{"enabled", "requireTPMVerification"} {
		It("When a patch sets "+field+" to null it should reject without changing the policy", func() {
			handler := makeHandler(policyAPIValidator{})
			var policy api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
			policy.Spec.Enabled, policy.Spec.RequireTPMVerification = true, true
			body, err := json.Marshal(policy)
			Expect(err).NotTo(HaveOccurred())
			created := request(handler, http.MethodPost, "", body, suite.Ctx)
			Expect(created.Code).To(Equal(201), created.Body.String())
			Expect(json.Unmarshal(created.Body.Bytes(), &policy)).To(Succeed())
			body = []byte(fmt.Sprintf(`[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec/%s","value":null}]`, *policy.Metadata.ResourceVersion, field))
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader(body)).WithContext(suite.Ctx)
			req.Header.Set("Content-Type", "application/json-patch+json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			Expect(response.Code).To(Equal(400), response.Body.String())
			retained := request(handler, http.MethodGet, "/west", nil, suite.Ctx)
			Expect(retained.Code).To(Equal(200))
			Expect(retained.Body.String()).To(MatchJSON(created.Body.String()))
		})
	}

	DescribeTable("When policy numeric inputs cross the API it should enforce nullable int32 limits", func(value string, expected *int32, valid bool) {
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		document := func(name, version, limit string) []byte {
			var policy map[string]json.RawMessage
			Expect(json.Unmarshal(policyJSON, &policy)).To(Succeed())
			metadata := map[string]string{"name": name}
			if version != "" {
				metadata["resourceVersion"] = version
			}
			var err error
			policy["metadata"], err = json.Marshal(metadata)
			Expect(err).NotTo(HaveOccurred())
			if limit != "omitted" {
				var spec map[string]json.RawMessage
				Expect(json.Unmarshal(policy["spec"], &spec)).To(Succeed())
				spec["approvalLimit"] = json.RawMessage(limit)
				policy["spec"], err = json.Marshal(spec)
				Expect(err).NotTo(HaveOccurred())
			}
			body, err := json.Marshal(policy)
			Expect(err).NotTo(HaveOccurred())
			return body
		}
		assertLimit := func(response *httptest.ResponseRecorder, code int, limit *int32) api.EnrollmentApprovalPolicy {
			Expect(response.Code).To(Equal(code), response.Body.String())
			var decoded api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(response.Body.Bytes(), &decoded)).To(Succeed())
			Expect(decoded.Spec.ApprovalLimit).To(Equal(limit))
			Expect(decoded.Status.EnrollmentCount).To(BeZero())
			return decoded
		}
		create := func(name, limit string, want *int32) api.EnrollmentApprovalPolicy {
			response := request(handler, http.MethodPost, "", document(name, "", limit), suite.Ctx)
			created := assertLimit(response, 201, want)
			read := assertLimit(request(handler, http.MethodGet, "/"+name, nil, suite.Ctx), 200, want)
			Expect(read).To(Equal(created))
			return read
		}
		if valid {
			create("west", value, expected)
		} else {
			post := request(handler, http.MethodPost, "", document("west", "", value), suite.Ctx)
			Expect(post.Code).To(Equal(400), post.Body.String())
			Expect(request(handler, http.MethodGet, "/west", nil, suite.Ctx).Code).To(Equal(404))
		}

		putSeed := create("put-seed", "5", lo.ToPtr(int32(5)))
		patchSeed := create("patch-seed", "7", lo.ToPtr(int32(7)))
		put := request(handler, http.MethodPut, "/put-seed", document("put-seed", *putSeed.Metadata.ResourceVersion, value), suite.Ctx)
		patchValue := value
		if value == "omitted" {
			patchValue = "null"
		}
		body := fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"add","path":"/spec/approvalLimit","value":%s}]`, *patchSeed.Metadata.ResourceVersion, patchValue)
		patch := request(handler, http.MethodPatch, "/patch-seed", body, suite.Ctx)
		for _, write := range []struct {
			path     string
			response *httptest.ResponseRecorder
			seed     api.EnrollmentApprovalPolicy
		}{
			{"/put-seed", put, putSeed},
			{"/patch-seed", patch, patchSeed},
		} {
			get := request(handler, http.MethodGet, write.path, nil, suite.Ctx)
			if valid {
				updated := assertLimit(write.response, 200, expected)
				Expect(updated.Metadata.ResourceVersion).NotTo(Equal(write.seed.Metadata.ResourceVersion))
				Expect(assertLimit(get, 200, expected)).To(Equal(updated))
			} else {
				Expect(write.response.Code).To(Equal(400), write.response.Body.String())
				Expect(assertLimit(get, 200, write.seed.Spec.ApprovalLimit)).To(Equal(write.seed))
			}
		}
	},
		Entry("When omitted it should remain unlimited", "omitted", (*int32)(nil), true),
		Entry("When null it should remain unlimited", "null", (*int32)(nil), true),
		Entry("When zero it should remain explicit", "0", lo.ToPtr(int32(0)), true),
		Entry("When maximal it should remain exact", "2147483647", lo.ToPtr(int32(math.MaxInt32)), true),
		Entry("When negative it should reject", "-1", (*int32)(nil), false),
		Entry("When overflowing it should reject", "2147483648", (*int32)(nil), false),
		Entry("When fractional it should reject", "0.5", (*int32)(nil), false),
		Entry("When wrong type it should reject", `"bad"`, (*int32)(nil), false),
	)

	It("When the issuing credential is missing it should identify the spec field", func() {
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		body := bytes.ReplaceAll(policyJSON, []byte("commissioning"), []byte("unknown-credential"))
		response := request(handler, http.MethodPost, "", body, suite.Ctx)
		Expect(response.Code).To(Equal(400), response.Body.String())
		var status api.Status
		Expect(json.Unmarshal(response.Body.Bytes(), &status)).To(Succeed())
		Expect(status.Reason).To(Equal("InvalidPolicy"))
		Expect(status.Message).To(ContainSubstring("spec.certificateName"))
		Expect(status.Message).To(ContainSubstring("unknown-credential"))
	})

	It("When a credential exists only in another tenant it should return the public binding error", func() {
		other := uuid.New()
		Expect(suite.DB.WithContext(suite.Ctx).Create(&model.Organization{ID: other, ExternalID: other.String(), DisplayName: "Other tenant"}).Error).To(Succeed())
		Expect(suite.DB.WithContext(suite.Ctx).Create(&model.CertificateSigningRequest{
			NamedResource: model.NamedResource{OrgID: other, Name: "other-tenant-credential"},
			Spec:          model.MakeJSONField(domain.CertificateSigningRequestSpec{SignerName: suite.cfg.CA.DeviceEnrollmentSignerName}),
		}).Error).To(Succeed())
		body := bytes.ReplaceAll(policyJSON, []byte("commissioning"), []byte("other-tenant-credential"))
		response := request(makeHandler(policyservice.UnavailableExpressionValidator{}), http.MethodPost, "", body, suite.Ctx)
		Expect(response.Code).To(Equal(400), response.Body.String())
		var status api.Status
		Expect(json.Unmarshal(response.Body.Bytes(), &status)).To(Succeed())
		Expect(status.Reason).To(Equal("InvalidPolicy"))
		Expect(status.Message).To(ContainSubstring("spec.certificateName"))
	})

	It("When a credential awaits issuance it should allow a draft with a window and reject activation", func() {
		Expect(suite.DB.WithContext(suite.Ctx).Create(&model.CertificateSigningRequest{
			NamedResource: model.NamedResource{OrgID: suite.OrgID, Name: "awaiting-issuance"},
			Spec:          model.MakeJSONField(domain.CertificateSigningRequestSpec{SignerName: suite.cfg.CA.DeviceEnrollmentSignerName}),
		}).Error).To(Succeed())
		var draft api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &draft)).To(Succeed())
		draft.Spec.CertificateName = "awaiting-issuance"
		draft.Spec.AutoApprovalWindowDays = lo.ToPtr(int32(2))
		draft.Spec.ApprovalLimit = lo.ToPtr(int32(0))
		body, err := json.Marshal(draft)
		Expect(err).NotTo(HaveOccurred())
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		created := request(handler, http.MethodPost, "", body, suite.Ctx)
		Expect(created.Code).To(Equal(201), created.Body.String())
		Expect(json.Unmarshal(created.Body.Bytes(), &draft)).To(Succeed())
		body = fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec/enabled","value":true}]`, *draft.Metadata.ResourceVersion)
		result := request(handler, http.MethodPatch, "/west", body, suite.Ctx)
		Expect(result.Code).To(Equal(400), result.Body.String())
		Expect(result.Body.String()).To(ContainSubstring("enrollment credential must be issued and unrevoked"))
		Expect(draft.Spec.ApprovalLimit).To(Equal(lo.ToPtr(int32(0))))
		Expect(request(handler, http.MethodGet, "/west", nil, suite.Ctx).Body.String()).To(MatchJSON(created.Body.String()))
	})

	It("When the credential is retained by a deleted policy it should return a stable CSR delete conflict", func() {
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		Expect(request(handler, http.MethodPost, "", policyJSON, suite.Ctx).Code).To(Equal(201))
		Expect(request(handler, http.MethodDelete, "/west", nil, suite.Ctx).Code).To(Equal(200))
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/certificatesigningrequests/commissioning", nil).WithContext(suite.Ctx)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		Expect(response.Code).To(Equal(409), response.Body.String())
		var status api.Status
		Expect(json.Unmarshal(response.Body.Bytes(), &status)).To(Succeed())
		Expect(status.Message).To(Equal(flterrors.ErrEnrollmentCredentialRetained.Error()))
	})

	DescribeTable("When a credential becomes invalid it should allow disabling or deleting it without expression validation", func(state, method string) {
		handler := makeHandler(policyAPIValidator{})
		var candidate api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &candidate)).To(Succeed())
		candidate.Spec.Enabled = state == "revoked"
		if state == "expired" {
			// Seed the expired leaf before binding it. A retained leaf cannot
			// be replaced to simulate the passage of time.
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
			der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
			Expect(err).NotTo(HaveOccurred())
			certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			Expect(suite.DB.WithContext(suite.Ctx).Model(&model.CertificateSigningRequest{}).Where("org_id = ? AND name = ?", suite.OrgID, "commissioning").
				UpdateColumn("status", model.MakeJSONField(domain.CertificateSigningRequestStatus{Certificate: &certificate})).Error).To(Succeed())
		}
		body, err := json.Marshal(candidate)
		Expect(err).NotTo(HaveOccurred())
		response := request(handler, http.MethodPost, "", body, suite.Ctx)
		Expect(response.Code).To(Equal(201), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &candidate)).To(Succeed())
		Expect(suite.DB.Model(&model.EnrollmentApprovalPolicy{}).Where("org_id = ? AND name = ?", suite.OrgID, "west").UpdateColumn("status", model.MakeJSONField(domain.EnrollmentApprovalPolicyStatus{EnrollmentCount: 9})).Error).To(Succeed())
		if state == "revoked" {
			credentials := csrstore.NewCertificateSigningRequestStore(suite.DB, suite.Log, suite.cfg.CA.DeviceEnrollmentSignerName)
			_, _, err := credentials.Revoke(suite.Ctx, suite.OrgID, "commissioning", domain.EnrollmentCertificateRevocation{Reason: "retired", RevokedAt: time.Now(), RevokedBy: "test"}, nil)
			Expect(err).NotTo(HaveOccurred())
			current := request(handler, http.MethodGet, "/west", nil, suite.Ctx)
			Expect(current.Code).To(Equal(200), current.Body.String())
			Expect(json.Unmarshal(current.Body.Bytes(), &candidate)).To(Succeed())
		} else {
			// Represent a policy enabled before the credential expired.
			candidate.Spec.Enabled = true
			spec := convert.NewConverter().EnrollmentApprovalPolicy().ToDomain(candidate).Spec
			Expect(suite.DB.WithContext(suite.Ctx).Model(&model.EnrollmentApprovalPolicy{}).
				Where("org_id = ? AND name = ?", suite.OrgID, "west").UpdateColumn("spec", model.MakeJSONField(spec)).Error).To(Succeed())
		}
		// Saving an enabled policy still requires an eligible credential.
		metadata := candidate
		metadata.Status = nil
		metadata.Spec.Enabled = true
		metadata.Metadata.Labels = lo.ToPtr(map[string]string{"region": "west"})
		body, err = json.Marshal(metadata)
		Expect(err).NotTo(HaveOccurred())
		unavailable := makeHandler(policyservice.UnavailableExpressionValidator{})
		rejected := request(unavailable, http.MethodPut, "/west", body, suite.Ctx)
		Expect(rejected.Code).To(Equal(400), rejected.Body.String())
		Expect(rejected.Body.String()).To(ContainSubstring("InvalidPolicy"))
		candidate.Status = nil
		candidate.Spec.Enabled = false
		body, err = json.Marshal(candidate)
		Expect(err).NotTo(HaveOccurred())
		if method == http.MethodPatch {
			body = []byte(`[{"op":"test","path":"/metadata/resourceVersion","value":"` + *candidate.Metadata.ResourceVersion + `"},{"op":"replace","path":"/spec/enabled","value":false}]`)
		}
		handler = makeHandler(policyservice.UnavailableExpressionValidator{})
		send := func(ctx context.Context) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			if method == http.MethodPatch {
				req.Header.Set("Content-Type", "application/json-patch+json")
			}
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, req)
			return result
		}
		Expect(send(util.WithOrganizationID(suite.Ctx, uuid.New())).Code).To(Equal(404))
		organization := &model.Organization{ID: suite.OrgID}
		viewer := identity.NewMappedIdentity("viewer", "viewer", []*model.Organization{organization}, map[string][]string{suite.OrgID.String(): {api.RoleViewer}}, false, nil)
		Expect(send(context.WithValue(suite.Ctx, consts.MappedIdentityCtxKey, viewer)).Code).To(Equal(403))
		response = send(suite.Ctx)
		var retained model.EnrollmentApprovalPolicy
		Expect(suite.DB.Unscoped().Where("org_id = ? AND name = ?", suite.OrgID, "west").First(&retained).Error).To(Succeed())
		Expect(retained.Status.Data.EnrollmentCount).To(Equal(int64(9)))
		Expect(response.Code).To(Equal(200), response.Body.String())
		if method == http.MethodDelete {
			Expect(retained.DeletedAt.Valid).To(BeTrue())
			Expect(request(handler, http.MethodPost, "", policyJSON, suite.Ctx).Code).To(Equal(409))
		} else {
			Expect(retained.Spec.Data.Enabled).To(BeFalse())
			Expect(retained.DeletedAt.Valid).To(BeFalse())
			var disabled api.EnrollmentApprovalPolicy
			Expect(json.Unmarshal(response.Body.Bytes(), &disabled)).To(Succeed())
			disabled.Status, disabled.Spec.Enabled = nil, true
			body, err := json.Marshal(disabled)
			Expect(err).NotTo(HaveOccurred())
			if method == http.MethodPatch {
				body = fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec/enabled","value":true}]`, *disabled.Metadata.ResourceVersion)
			}
			rejected := request(handler, method, "/west", body, suite.Ctx)
			Expect(rejected.Code).To(Equal(400), rejected.Body.String())
			Expect(rejected.Body.String()).To(ContainSubstring("InvalidPolicy"))
		}
	},
		Entry("When a credential is revoked it should allow PUT to disable", "revoked", http.MethodPut),
		Entry("When a credential is revoked it should allow PATCH to disable", "revoked", http.MethodPatch),
		Entry("When a credential is revoked it should allow DELETE", "revoked", http.MethodDelete),
		Entry("When a credential is expired it should allow PUT to disable", "expired", http.MethodPut),
		Entry("When a credential is expired it should allow PATCH to disable", "expired", http.MethodPatch),
		Entry("When a credential is expired it should allow DELETE", "expired", http.MethodDelete),
	)
	It("When policy patch permission is denied it should reject limit changes without writes", func() {
		privileged := makeHandler(policyAPIValidator{})
		limited := makeHandlerWithAuth(policyAPIValidator{}, policyAPIAuthorizer{denyAction: "patch"})
		response := request(privileged, http.MethodPost, "", policyJSON, suite.Ctx)
		Expect(response.Code).To(Equal(201), response.Body.String())
		var created api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		patch := func(handler http.Handler, operation string) *httptest.ResponseRecorder {
			body := []byte(`[{"op":"test","path":"/metadata/resourceVersion","value":"` + *created.Metadata.ResourceVersion + `"},` + operation + `]`)
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader(body)).WithContext(suite.Ctx)
			req.Header.Set("Content-Type", "application/json-patch+json")
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, req)
			return result
		}
		response = patch(limited, `{"op":"replace","path":"/spec/approvalLimit","value":0}`)
		Expect(response.Code).To(Equal(403), response.Body.String())
		unlimited := request(privileged, http.MethodGet, "/west", nil, suite.Ctx)
		Expect(unlimited.Code).To(Equal(200), unlimited.Body.String())
		var unchanged api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(unlimited.Body.Bytes(), &unchanged)).To(Succeed())
		Expect(unchanged.Spec.ApprovalLimit).To(BeNil())
		Expect(unchanged.Metadata.ResourceVersion).To(Equal(created.Metadata.ResourceVersion))
		response = patch(privileged, `{"op":"add","path":"/spec/approvalLimit","value":10}`)
		Expect(response.Code).To(Equal(200), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		before := request(limited, http.MethodGet, "/west", nil, suite.Ctx).Body.String()
		for _, operation := range []string{
			`{"op":"add","path":"/spec/approvalLimit","value":12}`,
			`{"op":"replace","path":"/spec/approvalLimit","value":12}`,
			`{"op":"remove","path":"/spec/approvalLimit"}`,
			`{"op":"replace","path":"/spec","value":{"certificateName":"commissioning","matchExpression":"true","deviceLabels":{}}}`,
		} {
			response = patch(limited, operation)
			Expect(response.Code).To(Equal(403), response.Body.String())
			Expect(request(limited, http.MethodGet, "/west", nil, suite.Ctx).Body.String()).To(Equal(before))
		}
		for _, operation := range []string{
			`{"op":"move","from":"/spec/approvalLimit","path":"/spec/autoApprovalWindowDays"}`,
			`{"op":"copy","from":"/spec/approvalLimit","path":"/spec/autoApprovalWindowDays"}`,
		} {
			response = patch(privileged, operation)
			Expect(response.Code).To(Equal(400), response.Body.String())
			Expect(request(limited, http.MethodGet, "/west", nil, suite.Ctx).Body.String()).To(Equal(before))
		}
		response = patch(privileged, `{"op":"add","path":"/spec/autoApprovalWindowDays","value":10}`)
		Expect(response.Code).To(Equal(200), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		Expect(*created.Spec.ApprovalLimit).To(Equal(int32(10)))
		response = patch(privileged, `{"op":"replace","path":"/spec/approvalLimit","value":2147483647}`)
		Expect(response.Code).To(Equal(200), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		Expect(*created.Spec.ApprovalLimit).To(Equal(int32(2147483647)))
		before = request(privileged, http.MethodGet, "/west", nil, suite.Ctx).Body.String()
		for _, operation := range []string{
			`{"op":"replace","path":"/spec/approvalLimit","value":9223372036854775808}`,
			`{"op":"add","path":"/spec/unknown","value":true}`,
		} {
			response = patch(privileged, operation)
			Expect(response.Code).To(Equal(400), response.Body.String())
			Expect(request(privileged, http.MethodGet, "/west", nil, suite.Ctx).Body.String()).To(Equal(before))
		}
	})
	It("When real validation is unavailable it should store a disabled draft and reject enabled creation", func() {
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		draft := request(handler, http.MethodPost, "", policyJSON, suite.Ctx)
		Expect(draft.Code).To(Equal(201), draft.Body.String())
		var enabled api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &enabled)).To(Succeed())
		enabled.Metadata.Name = lo.ToPtr("enabled")
		enabled.Spec.Enabled = true
		body, err := json.Marshal(enabled)
		Expect(err).NotTo(HaveOccurred())
		response := request(handler, http.MethodPost, "", body, suite.Ctx)
		Expect(response.Code).To(Equal(503), response.Body.String())
		Expect(response.Body.String()).To(ContainSubstring("PolicyValidationUnavailable"))
		Expect(request(handler, http.MethodGet, "/enabled", nil, suite.Ctx).Code).To(Equal(404))
	})

	DescribeTable("When the compiler is unavailable it should gate only enabled expression writes", func(method, operation string, want int) {
		var initial api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &initial)).To(Succeed())
		initial.Spec.Enabled = operation != "enable" && operation != "draft edit"
		body, err := json.Marshal(initial)
		Expect(err).NotTo(HaveOccurred())
		created := request(makeHandler(policyAPIValidator{}), http.MethodPost, "", body, suite.Ctx)
		Expect(created.Code).To(Equal(201), created.Body.String())
		Expect(json.Unmarshal(created.Body.Bytes(), &initial)).To(Succeed())
		candidate := initial
		candidate.Status = nil
		var patch string
		switch operation {
		case "enable":
			candidate.Spec.Enabled = true
			patch = `{"op":"replace","path":"/spec/enabled","value":true}`
		case "expression", "draft edit":
			candidate.Spec.MatchExpression = "false"
			patch = `{"op":"replace","path":"/spec/matchExpression","value":"false"}`
		case "metadata":
			candidate.Metadata.Labels = lo.ToPtr(map[string]string{"region": "west"})
			patch = `{"op":"add","path":"/metadata/labels","value":{"region":"west"}}`
		}
		if method == http.MethodPut {
			body, err = json.Marshal(candidate)
			Expect(err).NotTo(HaveOccurred())
		} else {
			body = fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},%s]`, *initial.Metadata.ResourceVersion, patch)
		}
		handler := makeHandler(policyservice.UnavailableExpressionValidator{})
		response := request(handler, method, "/west", body, suite.Ctx)
		Expect(response.Code).To(Equal(want), response.Body.String())
		read := request(handler, http.MethodGet, "/west", nil, suite.Ctx)
		Expect(read.Code).To(Equal(200))
		if want == 503 {
			Expect(response.Body.String()).To(ContainSubstring("PolicyValidationUnavailable"))
			Expect(read.Body.String()).To(MatchJSON(created.Body.String()))
			return
		}
		Expect(read.Body.String()).To(MatchJSON(response.Body.String()))
		var updated api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(read.Body.Bytes(), &updated)).To(Succeed())
		Expect(updated.Spec).To(Equal(candidate.Spec))
		Expect(updated.Status.EnrollmentCount).To(BeZero())
		if operation == "metadata" {
			Expect(updated.Metadata.Labels).To(Equal(candidate.Metadata.Labels))
		}
	},
		Entry("When PUT enables a draft it should require validation", http.MethodPut, "enable", 503),
		Entry("When PATCH enables a draft it should require validation", http.MethodPatch, "enable", 503),
		Entry("When PUT changes an enabled expression it should require validation", http.MethodPut, "expression", 503),
		Entry("When PATCH changes an enabled expression it should require validation", http.MethodPatch, "expression", 503),
		Entry("When PUT changes a label it should allow the enabled policy edit", http.MethodPut, "metadata", 200),
		Entry("When PATCH changes a label it should allow the enabled policy edit", http.MethodPatch, "metadata", 200),
		Entry("When PUT edits a disabled expression it should save the draft", http.MethodPut, "draft edit", 200),
		Entry("When PATCH edits a disabled expression it should save the draft", http.MethodPatch, "draft edit", 200),
	)
	DescribeTable("When an enabled policy expression fails validation it should reject the edit", func(method string) {
		var initial api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(policyJSON, &initial)).To(Succeed())
		initial.Spec.Enabled = true
		body, err := json.Marshal(initial)
		Expect(err).NotTo(HaveOccurred())
		handler := makeHandler(rejectingPolicyValidator{})
		created := request(handler, http.MethodPost, "", body, suite.Ctx)
		Expect(created.Code).To(Equal(201), created.Body.String())
		Expect(json.Unmarshal(created.Body.Bytes(), &initial)).To(Succeed())
		initial.Status = nil
		initial.Spec.MatchExpression = "true &&"
		if method == http.MethodPatch {
			body = fmt.Appendf(nil, `[{"op":"test","path":"/metadata/resourceVersion","value":%q},{"op":"replace","path":"/spec/matchExpression","value":"true &&"}]`, *initial.Metadata.ResourceVersion)
		} else {
			body, err = json.Marshal(initial)
			Expect(err).NotTo(HaveOccurred())
		}
		response := request(handler, method, "/west", body, suite.Ctx)
		Expect(response.Code).To(Equal(400), response.Body.String())
		var status api.Status
		Expect(json.Unmarshal(response.Body.Bytes(), &status)).To(Succeed())
		Expect(status.Reason).To(Equal("InvalidPolicy"))
		Expect(status.Message).To(Equal("spec.matchExpression is invalid"))
		Expect(request(handler, http.MethodGet, "/west", nil, suite.Ctx).Body.String()).To(MatchJSON(created.Body.String()))
	},
		Entry("When PUT supplies an invalid expression it should leave the policy unchanged", http.MethodPut),
		Entry("When PATCH supplies an invalid expression it should leave the policy unchanged", http.MethodPatch),
	)

	It("When authorized lifecycle uses a test-only provider it should protect versions, bindings and status", func() {
		handler := makeHandler(policyAPIValidator{})
		response := request(handler, http.MethodPost, "", policyJSON, suite.Ctx)
		Expect(response.Code).To(Equal(201), response.Body.String())
		var created api.EnrollmentApprovalPolicy
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		Expect(created.Status).NotTo(BeNil())
		Expect(created.Status.EnrollmentCount).To(Equal(int64(0)))
		response = request(handler, http.MethodGet, "?limit=1&fieldSelector=metadata.name%3Dwest", nil, suite.Ctx)
		Expect(response.Code).To(Equal(200), response.Body.String())
		var listed api.EnrollmentApprovalPolicyList
		Expect(json.Unmarshal(response.Body.Bytes(), &listed)).To(Succeed())
		Expect(listed.Items).To(HaveLen(1))
		Expect(listed.Items[0].Metadata.Name).To(Equal(created.Metadata.Name))
		Expect(listed.Items[0].Status.EnrollmentCount).To(Equal(int64(0)))
		response = request(handler, http.MethodGet, "?fieldSelector=spec.unknown%3Dx", nil, suite.Ctx)
		Expect(response.Code).To(Equal(400), response.Body.String())
		response = request(handler, http.MethodGet, "/west", nil, suite.Ctx)
		Expect(response.Code).To(Equal(200))
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		Expect(created.Status.EnrollmentCount).To(Equal(int64(0)))
		Expect(request(handler, http.MethodGet, "/west/status", nil, suite.Ctx).Code).To(Equal(404))
		Expect(request(handler, http.MethodPut, "/west", policyJSON, suite.Ctx).Code).To(Equal(409))
		foreignContext := util.WithOrganizationID(suite.Ctx, uuid.New())
		Expect(request(handler, http.MethodGet, "/west", nil, foreignContext).Code).To(Equal(404))
		Expect(request(handler, http.MethodGet, "/west/status", nil, foreignContext).Code).To(Equal(404))
		response = request(handler, http.MethodGet, "", nil, foreignContext)
		Expect(response.Code).To(Equal(200), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &listed)).To(Succeed())
		Expect(listed.Items).To(BeEmpty())
		created.Status = nil
		created.Spec.Enabled = true
		changed, err := json.Marshal(created)
		Expect(err).NotTo(HaveOccurred())
		response = request(handler, http.MethodPut, "/west", changed, suite.Ctx)
		Expect(response.Code).To(Equal(200), response.Body.String())
		Expect(json.Unmarshal(response.Body.Bytes(), &created)).To(Succeed())
		patch := []byte(`[{"op":"test","path":"/metadata/resourceVersion","value":"` + *created.Metadata.ResourceVersion + `"},{"op":"replace","path":"/spec/enabled","value":false}]`)
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/enrollmentapprovalpolicies/west", bytes.NewReader(patch)).WithContext(suite.Ctx)
		req.Header.Set("Content-Type", "application/json-patch+json")
		patched := httptest.NewRecorder()
		handler.ServeHTTP(patched, req)
		Expect(patched.Code).To(Equal(200), patched.Body.String())
		Expect(json.Unmarshal(patched.Body.Bytes(), &created)).To(Succeed())
		created.Status = nil
		created.Spec.CertificateName = "other"
		changed, err = json.Marshal(created)
		Expect(err).NotTo(HaveOccurred())
		Expect(request(handler, http.MethodPut, "/west", changed, suite.Ctx).Code).To(Equal(409))
		organization := &model.Organization{ID: suite.OrgID}
		viewer := identity.NewMappedIdentity("viewer", "viewer", []*model.Organization{organization}, map[string][]string{suite.OrgID.String(): {api.RoleViewer}}, false, nil)
		viewerCtx := context.WithValue(suite.Ctx, consts.MappedIdentityCtxKey, viewer)
		Expect(request(handler, http.MethodPost, "", policyJSON, viewerCtx).Code).To(Equal(403))
		Expect(request(handler, http.MethodDelete, "/west", nil, suite.Ctx).Code).To(Equal(200))
		Expect(request(handler, http.MethodPost, "", policyJSON, suite.Ctx).Code).To(Equal(409))
	})
})
