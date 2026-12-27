package enrollmentrequest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	authcommon "github.com/flightctl/flightctl/internal/auth/common"
	cacfg "github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/kvstore"
	csrservice "github.com/flightctl/flightctl/internal/service/certificatesigningrequest"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	enrollmenthooknotifysecretsstore "github.com/flightctl/flightctl/internal/store/enrollmenthooknotifysecrets"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	statusSuccessCode    = int32(200)
	statusCreatedCode    = int32(201)
	statusBadRequestCode = int32(400)
	statusNotFoundCode   = int32(404)
	statusConflictCode   = int32(409)
)

// fakeEnrollmentRequestStore is a small in-memory implementation of
// internal/store/enrollmentrequest.Store.
type fakeEnrollmentRequestStore struct {
	items       map[string]*domain.EnrollmentRequest
	credentials *fakeCSRService
	devices     *fakeDeviceStore
}

func newFakeEnrollmentRequestStore() *fakeEnrollmentRequestStore {
	return &fakeEnrollmentRequestStore{items: map[string]*domain.EnrollmentRequest{}}
}

func (f *fakeEnrollmentRequestStore) GetAdmissionSnapshot(ctx context.Context, orgID uuid.UUID, name string) (*enrollmentrequeststore.AdmissionSnapshot, error) {
	request, err := f.Get(ctx, orgID, name)
	if err != nil {
		return nil, err
	}
	request, err = store.CloneJSON(request)
	if err != nil {
		return nil, err
	}
	var credential *domain.CertificateSigningRequest
	if request.Status != nil && request.Status.EnrollmentCertificateName != nil {
		credential, err = store.CloneJSON(f.credentials.items[*request.Status.EnrollmentCertificateName])
		if err != nil {
			return nil, err
		}
	}
	return &enrollmentrequeststore.AdmissionSnapshot{Request: request, Credential: credential}, nil
}

func (f *fakeEnrollmentRequestStore) WithTransaction(ctx context.Context, apply func(context.Context) error) error {
	devices, err := store.CloneJSON(&f.devices.items)
	if err != nil {
		return err
	}
	requests, err := store.CloneJSON(&f.items)
	if err != nil {
		return err
	}
	deviceOrgs := maps.Clone(f.devices.orgs)
	if err := apply(ctx); err != nil {
		f.devices.items, f.items = *devices, *requests
		f.devices.orgs = deviceOrgs
		return err
	}
	return nil
}

func (f *fakeEnrollmentRequestStore) SaveAdmission(_ context.Context, _ uuid.UUID, request *domain.EnrollmentRequest, _ *domain.CertificateSigningRequest, _ *domain.EnrollmentApprovalPolicy) (*domain.EnrollmentRequest, error) {
	if request.Metadata.ResourceVersion != nil {
		if current, err := strconv.Atoi(*request.Metadata.ResourceVersion); err == nil {
			next := strconv.Itoa(current + 1)
			request.Metadata.ResourceVersion = &next
		}
	}
	f.items[*request.Metadata.Name] = request
	return store.CloneJSON(request)
}

func (*fakeEnrollmentRequestStore) ListEnabledPolicies(context.Context, uuid.UUID, uuid.UUID) ([]domain.EnrollmentApprovalPolicy, error) {
	return nil, nil
}

func (*fakeEnrollmentRequestStore) PendingNames(context.Context, uuid.UUID, string, int) ([]string, error) {
	return nil, nil
}

type fakeCSRService struct {
	csrservice.Service
	items  map[string]*domain.CertificateSigningRequest
	status domain.Status
}

func newFakeCSRService() *fakeCSRService {
	return &fakeCSRService{items: map[string]*domain.CertificateSigningRequest{}}
}

func (f *fakeCSRService) GetCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string) (*domain.CertificateSigningRequest, domain.Status) {
	if f.status.Code != 0 {
		return nil, f.status
	}
	csr, ok := f.items[name]
	if !ok {
		return nil, domain.StatusResourceNotFound(domain.CertificateSigningRequestKind, name)
	}
	result, err := store.CloneJSON(csr)
	if err != nil {
		return nil, domain.StatusInternalServerError(err.Error())
	}
	return result, domain.StatusOK()
}

func (f *fakeEnrollmentRequestStore) InitialMigration(ctx context.Context) error { return nil }

func (f *fakeEnrollmentRequestStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.EnrollmentRequest, apply enrollmentrequeststore.EnrollmentRequestApplyFunc) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error) {
	before, err := store.CloneJSON(f.items[name])
	if err != nil {
		return nil, nil, false, err
	}
	current, err := store.CloneJSON(before)
	if err != nil {
		return nil, nil, false, err
	}
	mutation := &enrollmentrequeststore.EnrollmentRequestMutation{EnrollmentRequest: current}
	if err := apply(mutation); err != nil {
		if errors.Is(err, store.ErrMutateSkipWrite) {
			return mutation.Resource(), before, false, nil
		}
		return nil, before, false, err
	}
	if mutation.Resource() == nil {
		return nil, before, false, flterrors.ErrResourceIsNil
	}
	persisted, err := store.CloneJSON(mutation.Resource())
	if err != nil {
		return nil, before, false, err
	}
	var result *domain.EnrollmentRequest
	if before == nil {
		result, err = f.Create(ctx, orgId, persisted)
	} else {
		result, _, err = f.Update(ctx, orgId, persisted)
	}
	if err != nil {
		return nil, before, before == nil, err
	}
	result, err = store.CloneJSON(result)
	return result, before, before == nil, err
}

func (f *fakeEnrollmentRequestStore) Create(ctx context.Context, orgId uuid.UUID, req *domain.EnrollmentRequest) (*domain.EnrollmentRequest, error) {
	name := lo.FromPtr(req.Metadata.Name)
	if _, exists := f.items[name]; exists {
		return nil, flterrors.ErrDuplicateName
	}
	f.items[name] = req
	return req, nil
}

func (f *fakeEnrollmentRequestStore) Update(ctx context.Context, orgId uuid.UUID, req *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, error) {
	name := lo.FromPtr(req.Metadata.Name)
	old, exists := f.items[name]
	if !exists {
		return nil, nil, flterrors.ErrResourceNotFound
	}
	f.items[name] = req
	return req, old, nil
}

func (f *fakeEnrollmentRequestStore) CreateOrUpdate(ctx context.Context, orgId uuid.UUID, req *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error) {
	name := lo.FromPtr(req.Metadata.Name)
	if _, exists := f.items[name]; exists {
		result, old, err := f.Update(ctx, orgId, req)
		return result, old, false, err
	}
	result, err := f.Create(ctx, orgId, req)
	return result, nil, true, err
}

func (f *fakeEnrollmentRequestStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.EnrollmentRequest, error) {
	er, ok := f.items[name]
	if !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	return er, nil
}

func (f *fakeEnrollmentRequestStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.EnrollmentRequestList, error) {
	var items []domain.EnrollmentRequest
	for _, er := range f.items {
		items = append(items, *er)
	}
	return &domain.EnrollmentRequestList{Items: items}, nil
}

func (f *fakeEnrollmentRequestStore) Delete(ctx context.Context, orgId uuid.UUID, name string) (bool, error) {
	if device := f.devices.items[name]; device != nil && device.Spec != nil && f.devices.orgs[name] == orgId {
		return false, enrollmentrequeststore.ErrEnrolledDeviceExists
	}
	if _, exists := f.items[name]; !exists {
		return false, nil
	}
	delete(f.items, name)
	return true, nil
}

func (f *fakeEnrollmentRequestStore) DenyEnrollmentRequestsForRevokedCredential(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, _ int) (int64, error) {
	var count int64
	for name, request := range f.items {
		if request.Status == nil || lo.FromPtr(request.Status.EnrollmentCertificateUid) != credentialUID.String() {
			continue
		}
		if domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) ||
			domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied) ||
			(request.Status.Approval != nil && request.Status.Approval.Approved) {
			continue
		}
		updated := *request
		domain.SetStatusCondition(&updated.Status.Conditions, domain.Condition{
			Type:    domain.ConditionTypeEnrollmentRequestDenied,
			Status:  domain.ConditionStatusTrue,
			Reason:  domain.EnrollmentCredentialRevokedReason,
			Message: domain.EnrollmentCredentialRevokedEnrollmentRequestMessage(credentialName),
		})
		f.items[name] = &updated
		count++
	}
	return count, nil
}

// fakeDeviceStore embeds devicestore.Store (nil) and overrides Get/Create/CreateOrUpdate
// used by allowCreationOrUpdate/deviceExists/createDeviceFromEnrollmentRequest.
type fakeDeviceStore struct {
	devicestore.Store
	items map[string]*domain.Device
	orgs  map[string]uuid.UUID
}

func newFakeDeviceStore() *fakeDeviceStore {
	return &fakeDeviceStore{
		items: map[string]*domain.Device{},
		orgs:  map[string]uuid.UUID{},
	}
}

func (f *fakeDeviceStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	d, ok := f.items[name]
	if !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	return d, nil
}

func (f *fakeDeviceStore) Create(ctx context.Context, orgId uuid.UUID, device *domain.Device, rendered *devicestore.DeviceRendered) (*domain.Device, error) {
	name := lo.FromPtr(device.Metadata.Name)
	if _, exists := f.items[name]; exists {
		return nil, flterrors.ErrDuplicateName
	}
	f.items[name] = device
	f.orgs[name] = orgId
	return device, nil
}

func (f *fakeDeviceStore) WithTransaction(ctx context.Context, fn func(context.Context) error) error {
	itemsBeforeTransaction := make(map[string]*domain.Device, len(f.items))
	for name, device := range f.items {
		itemsBeforeTransaction[name] = device
	}
	orgsBeforeTransaction := maps.Clone(f.orgs)
	if err := fn(ctx); err != nil {
		f.items = itemsBeforeTransaction
		f.orgs = orgsBeforeTransaction
		return err
	}
	return nil
}

func (f *fakeDeviceStore) CreateOrUpdate(ctx context.Context, orgId uuid.UUID, device *domain.Device, fieldsToUnset []string) (*domain.Device, *domain.Device, bool, error) {
	name := lo.FromPtr(device.Metadata.Name)
	existing := f.items[name]
	created := existing == nil
	f.items[name] = device
	f.orgs[name] = orgId
	return device, existing, created, nil
}

type fakeNotifySecretsStore struct {
	enrollmenthooknotifysecretsstore.Store
	createBatchErr error
}

func (f *fakeNotifySecretsStore) CreateBatch(_ context.Context, _ uuid.UUID, _ []model.EnrollmentHookNotifySecret) error {
	return f.createBatchErr
}

// fakeKVStore records the reconnection keys written after approval.
type fakeKVStore struct {
	kvstore.KVStore
	setNXKeys []string
}

func (f *fakeKVStore) SetNX(ctx context.Context, key string, value []byte) (bool, error) {
	f.setNXKeys = append(f.setNXKeys, key)
	return true, nil
}

// fakeEventsService is a recording fake for events.Service. EnrollmentRequest's own event
// decision logic (in handler.go's callback* methods) now calls CreateEvent directly, so
// tests assert on the actual emitted events (filtered by Reason where a scenario can emit
// more than one, e.g. approval also creates a device) rather than intercepting
// resource-specific callbacks that no longer exist on the slimmed events.Service interface.
type fakeEventsService struct {
	events.Service
	createdEvents []*domain.Event
	deleted       []string
}

func (f *fakeEventsService) CreateEvent(ctx context.Context, orgId uuid.UUID, event *domain.Event) {
	if event == nil {
		return
	}
	f.createdEvents = append(f.createdEvents, event)

}

func (f *fakeEventsService) PersistEvent(context.Context, uuid.UUID, *domain.Event) error {
	return nil
}

func (f *fakeEventsService) PublishEvent(ctx context.Context, orgID uuid.UUID, event *domain.Event) error {
	f.CreateEvent(ctx, orgID, event)
	return nil
}

func (f *fakeEventsService) HandleGenericResourceDeletedEvents(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	f.deleted = append(f.deleted, name)
}

func (f *fakeEventsService) createdWithReason(reason domain.EventReason) []*domain.Event {
	var matched []*domain.Event
	for _, e := range f.createdEvents {
		if e.Reason == reason {
			matched = append(matched, e)
		}
	}
	return matched
}

func newTestCA(t *testing.T) *crypto.CAClient {
	cfg := cacfg.NewDefault(t.TempDir())
	caClient, _, err := crypto.EnsureCA(cfg)
	require.NoError(t, err)
	return caClient
}

func newTestHandler(t *testing.T) (*ServiceHandler, *fakeEnrollmentRequestStore, *fakeDeviceStore, *fakeKVStore, *fakeEventsService) {
	handler, erStore, devStore, kv, ev, _ := newTestHandlerWithCSR(t)
	return handler, erStore, devStore, kv, ev
}

func newTestHandlerWithCSR(t *testing.T) (*ServiceHandler, *fakeEnrollmentRequestStore, *fakeDeviceStore, *fakeKVStore, *fakeEventsService, *fakeCSRService) {
	erStore := newFakeEnrollmentRequestStore()
	devStore := newFakeDeviceStore()
	kv := &fakeKVStore{}
	ev := &fakeEventsService{}
	csrSvc := newFakeCSRService()
	erStore.credentials, erStore.devices = csrSvc, devStore
	caClient := newTestCA(t)
	logger := logrus.New()
	handler, err := NewServiceHandler(erStore, devStore, csrSvc, caClient, kv, ev, logger, nil, "", "", nil, nil)
	require.NoError(t, err)
	return handler, erStore, devStore, kv, ev, csrSvc
}

func TestNewServiceHandlerRequiresAdmissionDependencies(t *testing.T) {
	caClient := newTestCA(t)
	devices := newFakeDeviceStore()
	eventsSvc := &fakeEventsService{}
	for _, test := range []struct {
		name    string
		devices devicestore.Store
		events  events.Service
		ca      *crypto.CAClient
		error   string
	}{
		{"When the device store is missing it should fail initialization", (*fakeDeviceStore)(nil), eventsSvc, caClient, "device store is required"},
		{"When the events service is missing it should fail initialization", devices, (*fakeEventsService)(nil), caClient, "enrollment events service is required"},
		{"When the signer is missing it should fail initialization", devices, eventsSvc, nil, "enrollment signing configuration is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler, err := NewServiceHandler(newFakeEnrollmentRequestStore(), test.devices, nil, test.ca, nil, test.events, logrus.New(), nil, "", "", nil, nil)
			require.ErrorContains(t, err, test.error)
			require.Nil(t, handler)
		})
	}
}

func adminContext() context.Context {
	mappedIdentity := identity.NewMappedIdentity("admin", "uid-admin", nil, nil, true, nil)
	return context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mappedIdentity)
}

type testEnrollmentIdentity struct {
	*authcommon.BaseIdentity
	csrName, csrUID *string
}

func (i *testEnrollmentIdentity) GetEnrollmentCSR() (name, uid *string) {
	return i.csrName, i.csrUID
}

func enrollmentContext(csrName, csrUID *string) context.Context {
	enrollmentIdentity := &testEnrollmentIdentity{
		BaseIdentity: authcommon.NewBaseIdentity("enrollment-agent", "enrollment-agent", nil),
		csrName:      csrName,
		csrUID:       csrUID,
	}
	return context.WithValue(context.Background(), consts.IdentityCtxKey, enrollmentIdentity)
}

// csrPEM generates a throwaway PEM-encoded PKCS#10 CSR for the given common name.
func csrPEM(t *testing.T, cn string) string {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	csrTemplate := x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: cn},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrBytes, err := x509.CreateCertificateRequest(rand.Reader, &csrTemplate, privateKey)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrBytes}))
}

func enrollmentCredentialFixture(t *testing.T, name, signerName string) domain.CertificateSigningRequest {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	csrTemplate := x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: name},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	csrBytes, err := x509.CreateCertificateRequest(rand.Reader, &csrTemplate, privateKey)
	require.NoError(t, err)
	now := time.Now()
	certificateTemplate := x509.Certificate{
		SerialNumber:       big.NewInt(1),
		Subject:            pkix.Name{CommonName: name},
		NotBefore:          now.Add(-time.Hour),
		NotAfter:           now.Add(time.Hour),
		KeyUsage:           x509.KeyUsageDigitalSignature,
		ExtKeyUsage:        []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	certificateBytes, err := x509.CreateCertificate(rand.Reader, &certificateTemplate, &certificateTemplate, &privateKey.PublicKey, privateKey)
	require.NoError(t, err)
	return domain.CertificateSigningRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
		Spec: domain.CertificateSigningRequestSpec{
			SignerName: signerName,
			Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrBytes}),
		},
		Status: &domain.CertificateSigningRequestStatus{
			Certificate: lo.ToPtr(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateBytes})),
			Conditions:  []domain.Condition{{Type: domain.ConditionTypeCertificateSigningRequestApproved, Status: domain.ConditionStatusTrue}},
			IssuedAt:    lo.ToPtr(now.Add(-time.Hour)),
		},
	}
}

func testEnrollmentRequest(name string) domain.EnrollmentRequest {
	return domain.EnrollmentRequest{
		ApiVersion: "v1beta1",
		Kind:       "EnrollmentRequest",
		Metadata: domain.ObjectMeta{
			Name: lo.ToPtr(name),
		},
		Spec: domain.EnrollmentRequestSpec{
			Csr: name,
		},
	}
}

func TestCreateEnrollmentRequest(t *testing.T) {
	t.Run("When the CSR is valid it should create the enrollment request", func(t *testing.T) {
		h, fakeStore, _, _, fakeEvents := newTestHandler(t)
		cn := "test-device"
		er := domain.EnrollmentRequest{
			ApiVersion: "v1beta1",
			Kind:       "EnrollmentRequest",
			Metadata:   domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:       domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
			Status:     &domain.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr("forged-origin"), EnrollmentCertificateUid: lo.ToPtr("forged-uid")},
		}

		result, status := h.CreateEnrollmentRequest(context.Background(), uuid.New(), er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.NotNil(t, result)
		require.Contains(t, fakeStore.items, cn)
		require.Nil(t, result.Status.EnrollmentCertificateName)
		require.Nil(t, result.Status.EnrollmentCertificateUid)
		require.Len(t, fakeEvents.createdWithReason(domain.EventReasonResourceCreated), 1)
	})

	t.Run("When the CSR is malformed it should return bad request", func(t *testing.T) {
		h, _, _, _, _ := newTestHandler(t)
		er := testEnrollmentRequest("not-a-csr")

		_, status := h.CreateEnrollmentRequest(context.Background(), uuid.New(), er)
		require.Equal(t, statusBadRequestCode, status.Code)
	})

	t.Run("When managed metadata fields are set by the caller CreateEnrollmentRequestFromUntrusted should clear them before creation", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "untrusted-device"
		er := domain.EnrollmentRequest{
			ApiVersion: "v1beta1",
			Kind:       "EnrollmentRequest",
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr(cn),
				Owner:      lo.ToPtr("someone"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		_, status := CreateEnrollmentRequestFromUntrusted(context.Background(), h, uuid.New(), er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Nil(t, fakeStore.items[cn].Metadata.Owner)
		require.Nil(t, fakeStore.items[cn].Metadata.Generation)
	})

	t.Run("When managed metadata fields are set by the caller CreateEnrollmentRequest (trusted) should preserve them", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "trusted-device"
		er := domain.EnrollmentRequest{
			ApiVersion: "v1beta1",
			Kind:       "EnrollmentRequest",
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr(cn),
				Owner:      lo.ToPtr("someone"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		_, status := h.CreateEnrollmentRequest(context.Background(), uuid.New(), er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Equal(t, "someone", lo.FromPtr(fakeStore.items[cn].Metadata.Owner))
		require.Equal(t, int64(5), lo.FromPtr(fakeStore.items[cn].Metadata.Generation))
	})

	t.Run("When enrollment authentication supplies a CSR it should persist its name and UID", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "enrollment-identity-device"
		credentialName, credentialUID := "enrollment-credential", uuid.NewString()
		er := domain.EnrollmentRequest{
			ApiVersion: "v1beta1",
			Kind:       "EnrollmentRequest",
			Metadata:   domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:       domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		result, status := h.CreateEnrollmentRequest(enrollmentContext(&credentialName, &credentialUID), uuid.New(), er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Equal(t, &credentialName, result.Status.EnrollmentCertificateName)
		require.Equal(t, &credentialName, fakeStore.items[cn].Status.EnrollmentCertificateName)
		require.Equal(t, &credentialUID, result.Status.EnrollmentCertificateUid)
		require.Equal(t, &credentialUID, fakeStore.items[cn].Status.EnrollmentCertificateUid)
	})
}

func TestListEnrollmentRequests(t *testing.T) {
	h, fakeStore, _, _, _ := newTestHandler(t)
	er := testEnrollmentRequest("foo")
	fakeStore.items["foo"] = &er

	result, status := h.ListEnrollmentRequests(context.Background(), uuid.New(), domain.ListEnrollmentRequestsParams{})
	require.Equal(t, statusSuccessCode, status.Code)
	require.Len(t, result.Items, 1)
}

func TestGetEnrollmentRequest(t *testing.T) {
	h, fakeStore, _, _, _ := newTestHandler(t)
	er := testEnrollmentRequest("foo")
	fakeStore.items["foo"] = &er

	result, status := h.GetEnrollmentRequest(context.Background(), uuid.New(), "foo")
	require.Equal(t, statusSuccessCode, status.Code)
	require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))

	_, status = h.GetEnrollmentRequest(context.Background(), uuid.New(), "missing")
	require.Equal(t, statusNotFoundCode, status.Code)
}

func TestReplaceEnrollmentRequest(t *testing.T) {
	t.Run("When no device exists it should replace the enrollment request", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "test-device-replace"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
			Status:   &domain.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr("forged-origin"), EnrollmentCertificateUid: lo.ToPtr("forged-uid")},
		}
		fakeStore.items[cn] = &er

		result, status := h.ReplaceEnrollmentRequest(context.Background(), uuid.New(), cn, er)
		require.Equal(t, statusSuccessCode, status.Code)
		require.NotNil(t, result)
	})

	t.Run("When a device with the same name already exists it should return bad request", func(t *testing.T) {
		h, fakeStore, fakeDevices, _, _ := newTestHandler(t)
		cn := "test-device-conflict"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}
		fakeStore.items[cn] = &er
		fakeDevices.items[cn] = &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)}}

		_, status := h.ReplaceEnrollmentRequest(context.Background(), uuid.New(), cn, er)
		require.Equal(t, statusBadRequestCode, status.Code)
	})

	t.Run("When managed metadata fields are set by the caller ReplaceEnrollmentRequestFromUntrusted should clear them before replacing", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		orgId := uuid.New()
		cn := "replace-untrusted"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr(cn),
				Owner:      lo.ToPtr("someone"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		_, status := ReplaceEnrollmentRequestFromUntrusted(context.Background(), h, orgId, cn, er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Nil(t, fakeStore.items[cn].Metadata.Owner)
		require.Nil(t, fakeStore.items[cn].Metadata.Generation)
	})

	t.Run("When managed metadata fields are set by the caller ReplaceEnrollmentRequest (trusted) should preserve them", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		orgId := uuid.New()
		cn := "replace-trusted"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr(cn),
				Owner:      lo.ToPtr("someone"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		_, status := h.ReplaceEnrollmentRequest(context.Background(), orgId, cn, er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Equal(t, "someone", lo.FromPtr(fakeStore.items[cn].Metadata.Owner))
		require.Equal(t, int64(5), lo.FromPtr(fakeStore.items[cn].Metadata.Generation))
	})

	t.Run("When creating by replacement it should persist the name and the UID of the authenticated CSR", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		orgId := uuid.New()
		cn := "replace-enrollment-identity"
		credentialName, credentialUID := "enrollment-credential", uuid.NewString()
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}

		result, status := h.ReplaceEnrollmentRequest(enrollmentContext(&credentialName, &credentialUID), orgId, cn, er)
		require.Equal(t, statusCreatedCode, status.Code)
		require.Equal(t, &credentialName, result.Status.EnrollmentCertificateName)
		require.Equal(t, &credentialName, fakeStore.items[cn].Status.EnrollmentCertificateName)
		require.Equal(t, &credentialUID, result.Status.EnrollmentCertificateUid)
		require.Equal(t, &credentialUID, fakeStore.items[cn].Status.EnrollmentCertificateUid)
	})

	t.Run("When the client supplies a stale resource version it should return conflict", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "replace-stale-version"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn), ResourceVersion: lo.ToPtr("7")},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}
		fakeStore.items[cn] = &er

		incoming := er
		incoming.Metadata.ResourceVersion = lo.ToPtr("6")
		_, status := h.ReplaceEnrollmentRequest(context.Background(), uuid.New(), cn, incoming)
		require.Equal(t, statusConflictCode, status.Code)
	})

	t.Run("When the client supplies the current resource version it should replace the enrollment request", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		cn := "replace-current-version"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn), ResourceVersion: lo.ToPtr("7")},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
		}
		fakeStore.items[cn] = &er

		incoming := er
		incoming.Spec.Csr = csrPEM(t, cn+"-updated")
		result, status := h.ReplaceEnrollmentRequest(context.Background(), uuid.New(), cn, incoming)
		require.Equal(t, statusSuccessCode, status.Code)
		require.NotNil(t, result)
		require.Equal(t, incoming.Spec.Csr, fakeStore.items[cn].Spec.Csr)
	})
}

func TestPatchEnrollmentRequest(t *testing.T) {
	h, fakeStore, _, _, _ := newTestHandler(t)
	cn := "test-device-patch"
	er := domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn), Labels: &map[string]string{"a": "b"}},
		Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn)},
	}
	fakeStore.items[cn] = &er

	t.Run("When the patch attempts to change metadata.name it should fail", func(t *testing.T) {
		var value interface{} = "bar"
		patch := domain.PatchRequest{{Op: "replace", Path: "/metadata/name", Value: &value}}
		_, status := h.PatchEnrollmentRequest(context.Background(), uuid.New(), cn, patch)
		require.Equal(t, statusBadRequestCode, status.Code)
	})

	t.Run("When the enrollment request does not exist it should return not found", func(t *testing.T) {
		var value interface{} = "bar"
		patch := domain.PatchRequest{{Op: "replace", Path: "/metadata/labels/a", Value: &value}}
		_, status := h.PatchEnrollmentRequest(context.Background(), uuid.New(), "missing", patch)
		require.Equal(t, statusNotFoundCode, status.Code)
	})
}

func TestDeleteEnrollmentRequest(t *testing.T) {
	t.Run("When no device exists it should delete the enrollment request", func(t *testing.T) {
		h, fakeStore, _, _, fakeEvents := newTestHandler(t)
		er := testEnrollmentRequest("foo")
		fakeStore.items["foo"] = &er

		status := h.DeleteEnrollmentRequest(context.Background(), uuid.New(), "foo")
		require.Equal(t, statusSuccessCode, status.Code)
		require.NotContains(t, fakeStore.items, "foo")
		require.Len(t, fakeEvents.deleted, 1)
	})

	t.Run("When an enrolled device with the same name exists in the organization it should return conflict", func(t *testing.T) {
		h, fakeStore, fakeDevices, _, _ := newTestHandler(t)
		orgID := uuid.New()
		er := testEnrollmentRequest("foo")
		fakeStore.items["foo"] = &er
		_, err := fakeDevices.Create(t.Context(), orgID, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}, Spec: &domain.DeviceSpec{}}, nil)
		require.NoError(t, err)

		status := h.DeleteEnrollmentRequest(t.Context(), orgID, "foo")
		require.Equal(t, statusConflictCode, status.Code)
		require.Contains(t, fakeStore.items, "foo")
	})

	t.Run("When the enrollment request is manually rejected it should allow deletion", func(t *testing.T) {
		h, fakeStore, _, _, _ := newTestHandler(t)
		er := testEnrollmentRequest("foo")
		er.Status = &domain.EnrollmentRequestStatus{
			Approval:  &domain.EnrollmentRequestApprovalStatus{Approved: false, ApprovedAt: time.Now().UTC(), ApprovedBy: "admin"},
			Rejection: &domain.EnrollmentRequestRejectionStatus{RejectedAt: time.Now().UTC(), RejectedBy: "admin", Reason: "Manually rejected"},
			Conditions: []domain.Condition{{
				Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: "ManuallyRejected",
			}},
		}
		fakeStore.items["foo"] = &er

		status := h.DeleteEnrollmentRequest(context.Background(), uuid.New(), "foo")
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.NotContains(t, fakeStore.items, "foo")
	})
}

func TestGetEnrollmentRequestStatus(t *testing.T) {
	h, fakeStore, _, _, _ := newTestHandler(t)
	er := testEnrollmentRequest("foo")
	fakeStore.items["foo"] = &er

	result, status := h.GetEnrollmentRequestStatus(context.Background(), uuid.New(), "foo")
	require.Equal(t, statusSuccessCode, status.Code)
	require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
}

func TestApproveEnrollmentRequest(t *testing.T) {
	t.Run("When approving manually it should merge submitted labels with administrator labels", func(t *testing.T) {
		handler, requests, devices, _, events := newTestHandler(t)
		name := "manual-approval-labels"
		request := domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: &name}, Spec: domain.EnrollmentRequestSpec{Csr: csrPEM(t, name), Labels: lo.ToPtr(map[string]string{"reported": "value", "shared": "reported"})}, Status: &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}}
		requests.items[name] = &request
		orgID := uuid.New()
		result, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: true, Labels: lo.ToPtr(map[string]string{"shared": "administrator"})})
		require.Equal(t, int32(200), status.Code, status.Message)
		require.Equal(t, map[string]string{"reported": "value", "shared": "administrator"}, *result.Labels)
		require.Len(t, devices.items, 1)
		require.Len(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApproved), 1)
		require.Empty(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApprovalFailed))
	})
	t.Run("When signing rejects the request it should report failure without publishing approval", func(t *testing.T) {
		handler, requests, devices, _, events := newTestHandler(t)
		name := "manual-invalid-signature"
		requests.items[name] = &domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: &name}, Spec: domain.EnrollmentRequestSpec{Csr: "invalid"}, Status: &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}}
		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, statusBadRequestCode, status.Code)
		require.Empty(t, devices.items)
		require.Nil(t, requests.items[name].Status.Certificate)
		require.Empty(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApproved))
		require.Len(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApprovalFailed), 1)
	})
	t.Run("When approving an unbound request it should use the public admission path", func(t *testing.T) {
		handler, requests, devices, kv, events := newTestHandler(t)
		name := "legacy-enrollment-device"
		orgID := uuid.New()
		request := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{
				Name:        &name,
				Annotations: lo.ToPtr(map[string]string{domain.DeviceAnnotationAwaitingReconnect: "true"}),
			},
			Spec:   domain.EnrollmentRequestSpec{Csr: csrPEM(t, name)},
			Status: &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
		}
		requests.items[name] = &request
		result, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, int32(200), status.Code, status.Message)
		require.True(t, result.Approved)
		require.NotNil(t, requests.items[name].Status.Certificate)
		require.Len(t, devices.items, 1)
		key := kvstore.AwaitingReconnectionKey{OrgID: orgID, DeviceName: name}
		require.Equal(t, []string{key.ComposeKey()}, kv.setNXKeys)
		require.Len(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApproved), 1)
	})
	t.Run("When approval is already committed it should return the recorded approval without events", func(t *testing.T) {
		h, fakeStore, _, _, fakeEvents := newTestHandler(t)
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR"},
			Status: &domain.EnrollmentRequestStatus{
				Approval:    &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedBy: "original"},
				Certificate: lo.ToPtr("persisted-certificate"),
				Conditions: []domain.Condition{{
					Type:    domain.ConditionTypeEnrollmentRequestApproved,
					Status:  domain.ConditionStatusTrue,
					Reason:  "ManuallyApproved",
					Message: "Approved by test",
				}},
			},
		}
		fakeStore.items["foo"] = &er

		result, status := h.ApproveEnrollmentRequest(adminContext(), uuid.New(), "foo", domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, statusSuccessCode, status.Code)
		require.Equal(t, er.Status.Approval, result)
		require.Empty(t, fakeEvents.createdEvents)
	})

	t.Run("When approval identity is absent it should report approval failure", func(t *testing.T) {
		h, fakeStore, _, _, fakeEvents := newTestHandler(t)
		cn := "test-device-noidentity"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn), DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
			Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
		}
		fakeStore.items[cn] = &er

		_, status := h.ApproveEnrollmentRequest(context.Background(), uuid.New(), cn, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, int32(500), status.Code)
		require.Len(t, fakeEvents.createdWithReason(domain.EventReasonEnrollmentRequestApprovalFailed), 1)
	})

	t.Run("When creating a non-TPM device it should report unsupported integrity", func(t *testing.T) {
		h, fakeStore, fakeDevices, _, fakeEvents := newTestHandler(t)
		cn := "test-device-approve"
		er := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(cn)},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, cn), DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
			Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
		}
		fakeStore.items[cn] = &er

		orgId := uuid.New()
		_, status := h.ApproveEnrollmentRequest(adminContext(), orgId, cn, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, int32(200), status.Code)

		device, err := fakeDevices.Get(context.Background(), orgId, cn)
		require.NoError(t, err)
		require.NotNil(t, device)
		require.Equal(t, domain.DeviceIntegrityStatusUnsupported, device.Status.Integrity.Status)
		require.Len(t, fakeEvents.createdWithReason(domain.EventReasonEnrollmentRequestApproved), 1)
	})

}

func TestManualEnrollmentRejection(t *testing.T) {
	t.Run("When a pending request is rejected it should record the manual rejection without enrolling", func(t *testing.T) {
		handler, requests, devices, _, events := newTestHandler(t)
		name := "reject-pending"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		result, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.NotNil(t, result)
		require.False(t, result.Approved)
		require.Equal(t, "admin", result.ApprovedBy)
		require.False(t, result.ApprovedAt.IsZero())

		current := requests.items[name]
		require.NotNil(t, current.Status)
		require.NotNil(t, current.Status.Rejection)
		require.Equal(t, "Manually rejected", current.Status.Rejection.Reason)
		require.Equal(t, "admin", current.Status.Rejection.RejectedBy)
		require.Equal(t, result.ApprovedAt, current.Status.Rejection.RejectedAt)
		require.NotNil(t, current.Status.Approval)
		require.False(t, current.Status.Approval.Approved)
		require.Nil(t, current.Status.Certificate)
		require.Empty(t, devices.items)

		denied := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
		require.NotNil(t, denied)
		require.Equal(t, domain.ConditionStatusTrue, denied.Status)
		require.Equal(t, "ManuallyRejected", denied.Reason)
		require.True(t, domain.IsStatusConditionFalse(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved))
		require.Empty(t, events.createdWithReason(domain.EventReasonEnrollmentRequestApproved))
	})

	t.Run("When a rejection reason is supplied it should record the trimmed reason", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-custom-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr("  Suspected cloned identity  "),
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)

		current := requests.items[name]
		require.NotNil(t, current.Status.Rejection)
		require.Equal(t, "Suspected cloned identity", current.Status.Rejection.Reason)
		denied := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
		require.NotNil(t, denied)
		require.Equal(t, "Suspected cloned identity by admin", denied.Message)
	})

	t.Run("When the schema default replaceLabels=false is present it should still record the rejection", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-schema-default-labels"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, ReplaceLabels: lo.ToPtr(false),
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.NotNil(t, requests.items[name].Status.Rejection)
	})

	t.Run("When a rejection reason is blank it should use the default", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-blank-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr("   "),
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.Equal(t, "Manually rejected", requests.items[name].Status.Rejection.Reason)
	})

	t.Run("When a rejection is repeated with a different reason it should keep the original decision", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-repeated-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr("first reason"),
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)

		_, status = handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr("second reason"),
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.Equal(t, "first reason", requests.items[name].Status.Rejection.Reason)
	})

	t.Run("When a reason is supplied with approval it should return bad request", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "approve-with-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: true, Reason: lo.ToPtr("why"),
		})
		require.Equal(t, statusBadRequestCode, status.Code, status.Message)
	})

	t.Run("When a blank reason is supplied with approval it should return bad request", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "approve-with-blank-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: true, Reason: lo.ToPtr("   "),
		})
		require.Equal(t, statusBadRequestCode, status.Code, status.Message)
	})

	t.Run("When the rejection reason is too long it should return bad request", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-long-reason"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Reason: lo.ToPtr(strings.Repeat("a", 1025)),
		})
		require.Equal(t, statusBadRequestCode, status.Code, status.Message)
		require.Nil(t, requests.items[name].Status.Rejection)
	})

	t.Run("When the request is already approved it should refuse rejection", func(t *testing.T) {
		handler, requests, devices, _, _ := newTestHandler(t)
		name := "reject-approved"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{
			Certificate: lo.ToPtr("management-certificate"),
			Approval:    &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedAt: time.Now().UTC(), ApprovedBy: "original"},
			Conditions: []domain.Condition{{
				Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue, Reason: "ManuallyApproved",
			}},
		}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusConflictCode, status.Code, status.Message)
		require.Nil(t, requests.items[name].Status.Rejection)
		require.True(t, requests.items[name].Status.Approval.Approved)
		require.Equal(t, "management-certificate", lo.FromPtr(requests.items[name].Status.Certificate))
		require.Empty(t, devices.items)
	})

	t.Run("When the request was denied by certificate revocation it should refuse manual decisions", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "revocation-denied"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{{
			Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentCredentialRevokedReason,
		}}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusConflictCode, status.Code, status.Message)
		_, status = handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, statusConflictCode, status.Code, status.Message)
		require.Nil(t, requests.items[name].Status.Rejection)
		require.True(t, domain.IsStatusConditionTrue(requests.items[name].Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
	})

	t.Run("When the same rejection is retried it should return the original decision", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-retry"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		first, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)

		otherActor := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, identity.NewMappedIdentity("other", "uid-other", nil, nil, true, nil))
		retry, status := handler.ApproveEnrollmentRequest(otherActor, uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.Equal(t, first.ApprovedBy, retry.ApprovedBy)
		require.Equal(t, first.ApprovedAt, retry.ApprovedAt)
		require.Equal(t, "admin", requests.items[name].Status.Rejection.RejectedBy)
		require.Equal(t, first.ApprovedAt, requests.items[name].Status.Rejection.RejectedAt)
	})

	t.Run("When a rejected request is approved without a resource version it should return bad request", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "override-missing-version"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		_, status = handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, statusBadRequestCode, status.Code, status.Message)
	})

	t.Run("When a rejected request is approved with a stale resource version it should return conflict", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "override-stale-version"
		orgID := uuid.New()
		request := testEnrollmentRequest(name)
		request.Metadata.ResourceVersion = lo.ToPtr("7")
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		_, status = handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: true, ResourceVersion: lo.ToPtr("7")})
		require.Equal(t, statusConflictCode, status.Code, status.Message)
	})

	t.Run("When a rejected request is approved with its current resource version it should enroll and retain the rejection", func(t *testing.T) {
		handler, requests, devices, _, _, csrService := newTestHandlerWithCSR(t)
		name := "override-current-version"
		orgID := uuid.New()
		credentialName := "override-credential"
		credential := enrollmentCredentialFixture(t, credentialName, handler.ca.Cfg.DeviceEnrollmentSignerName)
		csrService.items[credentialName] = &credential

		request := testEnrollmentRequest(name)
		request.Metadata.ResourceVersion = lo.ToPtr("7")
		request.Spec.Csr = csrPEM(t, name)
		request.Status = &domain.EnrollmentRequestStatus{
			Conditions:                []domain.Condition{},
			EnrollmentCertificateName: lo.ToPtr(credentialName),
		}
		requests.items[name] = &request

		rejected, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		originalRejection := *requests.items[name].Status.Rejection
		currentVersion := requests.items[name].Metadata.ResourceVersion

		otherActor := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, identity.NewMappedIdentity("other", "uid-other", nil, nil, true, nil))
		approved, status := handler.ApproveEnrollmentRequest(otherActor, orgID, name, domain.EnrollmentRequestApproval{Approved: true, ResourceVersion: currentVersion})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.True(t, approved.Approved)
		require.Equal(t, "other", approved.ApprovedBy)
		require.NotEqual(t, rejected.ApprovedAt, approved.ApprovedAt)

		current := requests.items[name]
		require.NotNil(t, current.Status.Certificate)
		require.True(t, current.Status.Approval.Approved)
		require.Equal(t, "other", current.Status.Approval.ApprovedBy)
		require.NotNil(t, current.Status.Rejection)
		require.Equal(t, originalRejection, *current.Status.Rejection)
		require.Len(t, devices.items, 1)
		require.True(t, domain.IsStatusConditionTrue(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved))
		require.Nil(t, domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
	})

	t.Run("When an unbound request is rejected it should allow an explicit override", func(t *testing.T) {
		handler, requests, devices, _, _ := newTestHandler(t)
		name := "override-unbound"
		orgID := uuid.New()
		request := domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: &name, ResourceVersion: lo.ToPtr("7")},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, name)},
			Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
		}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		rejected := requests.items[name]
		require.NotNil(t, rejected.Status.Rejection)
		require.Nil(t, rejected.Status.EnrollmentCertificateName)
		currentVersion := rejected.Metadata.ResourceVersion

		approved, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{
			Approved: true, ResourceVersion: currentVersion,
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.True(t, approved.Approved)

		current := requests.items[name]
		require.NotNil(t, current.Status.Certificate)
		require.True(t, current.Status.Approval.Approved)
		require.NotNil(t, current.Status.Rejection)
		require.Len(t, devices.items, 1)
	})

	t.Run("When rejection carries label options it should return bad request", func(t *testing.T) {
		handler, requests, _, _, _ := newTestHandler(t)
		name := "reject-with-labels"
		request := testEnrollmentRequest(name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: false, Labels: &map[string]string{"env": "production"},
		})
		require.Equal(t, statusBadRequestCode, status.Code, status.Message)
		require.Nil(t, requests.items[name].Status.Rejection)
	})

	t.Run("When a rejected request has a revoked credential it should refuse the override", func(t *testing.T) {
		handler, requests, devices, _, _, csrService := newTestHandlerWithCSR(t)
		name := "override-revoked-credential"
		orgID := uuid.New()
		credentialName := "revoked-credential"
		credential := enrollmentCredentialFixture(t, credentialName, handler.ca.Cfg.DeviceEnrollmentSignerName)
		credential.Status.Revocation = &domain.EnrollmentCertificateRevocation{RevokedAt: time.Now().UTC(), RevokedBy: "security", Reason: "compromised"}
		csrService.items[credentialName] = &credential

		request := testEnrollmentRequest(name)
		request.Metadata.ResourceVersion = lo.ToPtr("3")
		request.Spec.Csr = csrPEM(t, name)
		request.Status = &domain.EnrollmentRequestStatus{
			Conditions:                []domain.Condition{},
			EnrollmentCertificateName: lo.ToPtr(credentialName),
		}
		requests.items[name] = &request

		_, status := handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: false})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		currentVersion := requests.items[name].Metadata.ResourceVersion
		_, status = handler.ApproveEnrollmentRequest(adminContext(), orgID, name, domain.EnrollmentRequestApproval{Approved: true, ResourceVersion: currentVersion})
		require.Equal(t, statusConflictCode, status.Code, status.Message)
		require.Contains(t, status.Message, "the bound enrollment credential is unavailable or no longer valid")
		require.Nil(t, requests.items[name].Status.Certificate)
		require.NotNil(t, requests.items[name].Status.Rejection)
		require.Empty(t, devices.items)
	})

	t.Run("When an approval is retried it should return the original decision", func(t *testing.T) {
		handler, requests, devices, _, _ := newTestHandler(t)
		name := "approve-retry-device-1234"
		request := testEnrollmentRequest(name)
		request.Spec.Csr = csrPEM(t, name)
		request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}
		requests.items[name] = &request

		first, status := handler.ApproveEnrollmentRequest(adminContext(), uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: true, Labels: &map[string]string{"env": "first"},
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)

		otherActor := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, identity.NewMappedIdentity("other", "uid-other", nil, nil, true, nil))
		retry, status := handler.ApproveEnrollmentRequest(otherActor, uuid.New(), name, domain.EnrollmentRequestApproval{
			Approved: true, Labels: &map[string]string{"env": "second"},
		})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		require.Equal(t, "admin", retry.ApprovedBy)
		require.Equal(t, first.ApprovedAt, retry.ApprovedAt)
		require.Equal(t, "first", (*requests.items[name].Status.Approval.Labels)["env"])
		require.Len(t, devices.items, 1)
	})
}

func TestEnrollmentRequestSnapshots(testingT *testing.T) {
	handler, _, _, _, eventRecorder := newTestHandler(testingT)
	ctx := context.Background()
	orgID := uuid.New()
	name := "enrollment-snapshots"
	request := testEnrollmentRequest(name)
	request.Spec.Csr = csrPEM(testingT, name)
	request.Metadata.Labels = lo.ToPtr(map[string]string{"phase": "initial"})
	request.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{{
		Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse, Reason: "AwaitingApproval",
	}}}
	created, status := handler.ReplaceEnrollmentRequest(ctx, orgID, name, request)
	require.Equal(testingT, statusCreatedCode, status.Code)
	created.Metadata.Labels = lo.ToPtr(map[string]string{"phase": "replacement"})
	created.Status.Conditions[0].Reason = "ClientEdited"
	current, status := handler.GetEnrollmentRequest(ctx, orgID, name)
	require.Equal(testingT, statusSuccessCode, status.Code)
	require.Equal(testingT, map[string]string{"phase": "initial"}, *current.Metadata.Labels)
	require.Equal(testingT, "AwaitingApproval", current.Status.Conditions[0].Reason)

	updated, status := handler.ReplaceEnrollmentRequest(ctx, orgID, name, *created)
	require.Equal(testingT, statusSuccessCode, status.Code)
	require.Equal(testingT, map[string]string{"phase": "replacement"}, *updated.Metadata.Labels)
	updated.Status.Conditions[0].Reason = "ResponseEdited"
	current, status = handler.GetEnrollmentRequest(ctx, orgID, name)
	require.Equal(testingT, statusSuccessCode, status.Code)
	require.Equal(testingT, map[string]string{"phase": "replacement"}, *current.Metadata.Labels)
	require.Equal(testingT, "AwaitingApproval", current.Status.Conditions[0].Reason)
	require.Len(testingT, eventRecorder.createdEvents, 2)
	updateEvent := eventRecorder.createdEvents[1]
	require.Equal(testingT, domain.EventReasonResourceUpdated, updateEvent.Reason)
	require.NotNil(testingT, updateEvent.Details)
	details, err := updateEvent.Details.AsResourceUpdatedDetails()
	require.NoError(testingT, err)
	require.Equal(testingT, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels}, details.UpdatedFields)
}

func TestReplaceEnrollmentRequestStatus(t *testing.T) {
	h, _, _, _, _ := newTestHandler(t)
	er := testEnrollmentRequest("missing")

	_, status := h.ReplaceEnrollmentRequestStatus(context.Background(), uuid.New(), "missing", er)
	require.Equal(t, statusNotFoundCode, status.Code)
}

func TestReplaceEnrollmentRequestStatusPreservesUnboundRequest(t *testing.T) {
	handler, requests, _, _, _ := newTestHandler(t)
	name := "unbound"
	requests.items[name] = &domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: &name}}
	result, status := handler.ReplaceEnrollmentRequestStatus(t.Context(), uuid.New(), name, domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: &name},
		Status: &domain.EnrollmentRequestStatus{
			EnrollmentCertificateName: lo.ToPtr("other-credential"),
			EnrollmentCertificateUid:  lo.ToPtr(uuid.NewString()),
			Certificate:               lo.ToPtr("reported certificate"),
			Approval:                  &domain.EnrollmentRequestApprovalStatus{Approved: true},
			Conditions:                []domain.Condition{{Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue}},
		},
	})
	require.Equal(t, statusSuccessCode, status.Code)
	require.Nil(t, result.Status.EnrollmentCertificateName)
	require.Nil(t, result.Status.EnrollmentCertificateUid)
	require.True(t, enrollmentrequeststore.Pending(result))
	require.Nil(t, domain.FindStatusCondition(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved))
}

func TestReplaceEnrollmentRequestStatusPreservesAdmission(t *testing.T) {
	for _, actor := range []string{"administrator", "policy:policy"} {
		t.Run("When a stale status follows "+actor+" admission it should preserve the committed decision", func(t *testing.T) {
			handler, requests, _, _, _ := newTestHandler(t)
			name := "admitted"
			committed := &domain.EnrollmentRequestStatus{
				EnrollmentCertificateName: lo.ToPtr("credential"),
				EnrollmentCertificateUid:  lo.ToPtr("credential-uid"),
				Certificate:               lo.ToPtr("committed certificate"),
				Approval:                  &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedBy: actor},
				Conditions: []domain.Condition{{
					Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue, LastTransitionTime: time.Now().UTC(),
				}},
			}
			requests.items[name] = &domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: &name}, Status: committed}
			result, status := handler.ReplaceEnrollmentRequestStatus(context.Background(), uuid.New(), name, domain.EnrollmentRequest{
				Metadata: domain.ObjectMeta{Name: &name}, Status: &domain.EnrollmentRequestStatus{},
			})
			require.Equal(t, statusSuccessCode, status.Code)
			require.Equal(t, committed, result.Status)
			require.Equal(t, committed, requests.items[name].Status)
		})
	}
}

func TestDenyEnrollmentRequestsForRevokedCredential(t *testing.T) {
	h, store, _, _, _ := newTestHandler(t)
	orgId := uuid.New()
	credentialName, credentialUID := "credential-1", uuid.New()
	store.items["pending"] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("pending")},
		Status:   &domain.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr(credentialName), EnrollmentCertificateUid: lo.ToPtr(credentialUID.String())},
	}
	store.items["approved"] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("approved")},
		Status: &domain.EnrollmentRequestStatus{
			EnrollmentCertificateName: lo.ToPtr(credentialName),
			EnrollmentCertificateUid:  lo.ToPtr(credentialUID.String()),
			Conditions: []domain.Condition{{
				Type:   domain.ConditionTypeEnrollmentRequestApproved,
				Status: domain.ConditionStatusTrue,
			}},
		},
	}
	store.items["deleted-credential"] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("deleted-credential")},
		Status:   &domain.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr(credentialName), EnrollmentCertificateUid: lo.ToPtr(uuid.NewString())},
	}

	count, status := h.DenyEnrollmentRequestsForRevokedCredential(context.Background(), orgId, credentialUID, credentialName, domain.EnrollmentCredentialRevocationBatchSize)

	require.Equal(t, statusSuccessCode, status.Code)
	require.Equal(t, int64(1), count)
	condition := domain.FindStatusCondition(store.items["pending"].Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
	require.NotNil(t, condition)
	require.Equal(t, domain.ConditionStatusTrue, condition.Status)
	require.Equal(t, domain.EnrollmentCredentialRevokedReason, condition.Reason)
	require.Nil(t, domain.FindStatusCondition(store.items["approved"].Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
	require.Nil(t, domain.FindStatusCondition(store.items["deleted-credential"].Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
}

func TestReplaceEnrollmentRequestStatusPreservesRevocationDenial(t *testing.T) {
	h, store, _, _, _ := newTestHandler(t)
	name := "revoked-pending"
	credentialName := "credential-1"
	store.items[name] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
		Status: &domain.EnrollmentRequestStatus{
			EnrollmentCertificateName: lo.ToPtr(credentialName),
			Conditions: []domain.Condition{{
				Type:    domain.ConditionTypeEnrollmentRequestDenied,
				Status:  domain.ConditionStatusTrue,
				Reason:  domain.EnrollmentCredentialRevokedReason,
				Message: "Enrollment credential was revoked",
			}},
		},
	}

	result, status := h.ReplaceEnrollmentRequestStatus(context.Background(), uuid.New(), name, domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
		Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
	})

	require.Equal(t, statusSuccessCode, status.Code)
	require.NotNil(t, result)
	require.Equal(t, &credentialName, result.Status.EnrollmentCertificateName)
	condition := domain.FindStatusCondition(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
	require.NotNil(t, condition)
	require.Equal(t, domain.EnrollmentCredentialRevokedReason, condition.Reason)
}

func TestReplaceEnrollmentRequestStatusPreservesManualRejection(t *testing.T) {
	handler, requests, _, _, _ := newTestHandler(t)
	name := "manually-rejected"
	rejectedAt := time.Now().UTC()
	rejection := &domain.EnrollmentRequestRejectionStatus{RejectedAt: rejectedAt, RejectedBy: "admin", Reason: "Manually rejected"}
	approval := &domain.EnrollmentRequestApprovalStatus{Approved: false, ApprovedAt: rejectedAt, ApprovedBy: "admin"}
	committed := &domain.EnrollmentRequestStatus{
		EnrollmentCertificateName: lo.ToPtr("credential"),
		Approval:                  approval,
		Rejection:                 rejection,
		Conditions: []domain.Condition{
			{Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse, Reason: "ManuallyRejected"},
			{Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: "ManuallyRejected"},
		},
	}
	requests.items[name] = &domain.EnrollmentRequest{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)}, Status: committed}

	result, status := handler.ReplaceEnrollmentRequestStatus(context.Background(), uuid.New(), name, domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
		Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
	})

	require.Equal(t, statusSuccessCode, status.Code)
	require.NotNil(t, result.Status.Rejection)
	require.True(t, rejection.RejectedAt.Equal(result.Status.Rejection.RejectedAt))
	require.Equal(t, rejection.RejectedBy, result.Status.Rejection.RejectedBy)
	require.Equal(t, rejection.Reason, result.Status.Rejection.Reason)
	require.NotNil(t, result.Status.Approval)
	require.False(t, result.Status.Approval.Approved)
	require.Equal(t, approval.ApprovedBy, result.Status.Approval.ApprovedBy)
	require.True(t, approval.ApprovedAt.Equal(result.Status.Approval.ApprovedAt))
	require.True(t, domain.IsStatusConditionFalse(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved))
	require.True(t, domain.IsStatusConditionTrue(result.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))

	pending := "pending"
	pendingRejection := &domain.EnrollmentRequestRejectionStatus{RejectedAt: rejectedAt, RejectedBy: "agent", Reason: "Untrusted"}
	requests.items[pending] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(pending)},
		Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}},
	}
	result, status = handler.ReplaceEnrollmentRequestStatus(context.Background(), uuid.New(), pending, domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(pending)},
		Status:   &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}, Rejection: pendingRejection},
	})
	require.Equal(t, statusSuccessCode, status.Code)
	require.Nil(t, result.Status.Rejection)
}

func TestReplaceEnrollmentRequestPreservesRejectionOnReportUpdate(t *testing.T) {
	handler, requests, _, _, _ := newTestHandler(t)
	name := "rejected-report-update"
	rejectedAt := time.Now().UTC()
	rejection := &domain.EnrollmentRequestRejectionStatus{RejectedAt: rejectedAt, RejectedBy: "admin", Reason: "Manually rejected"}
	requests.items[name] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), ResourceVersion: lo.ToPtr("5")},
		Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, name)},
		Status: &domain.EnrollmentRequestStatus{
			Approval:  &domain.EnrollmentRequestApprovalStatus{Approved: false, ApprovedAt: rejectedAt, ApprovedBy: "admin"},
			Rejection: rejection,
			Conditions: []domain.Condition{
				{Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse, Reason: "ManuallyRejected"},
				{Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: "ManuallyRejected"},
			},
		},
	}
	replacement := testEnrollmentRequest(name)
	replacement.Metadata.ResourceVersion = lo.ToPtr("5")
	replacement.Spec.Csr = csrPEM(t, name)
	replacement.Spec.DeviceStatus = lo.ToPtr(domain.NewDeviceStatus())
	replacement.Status = &domain.EnrollmentRequestStatus{Conditions: []domain.Condition{}}

	result, status := handler.ReplaceEnrollmentRequest(context.Background(), uuid.New(), name, replacement)
	require.Equal(t, statusSuccessCode, status.Code, status.Message)
	require.NotNil(t, result.Status.Rejection)
	require.Equal(t, rejection.RejectedBy, result.Status.Rejection.RejectedBy)
	require.NotNil(t, result.Spec.DeviceStatus)
}

func TestPatchEnrollmentRequestPreservesRejectionOnReportUpdate(t *testing.T) {
	handler, requests, _, _, _ := newTestHandler(t)
	name := "rejected-report-patch"
	rejectedAt := time.Now().UTC()
	rejection := &domain.EnrollmentRequestRejectionStatus{RejectedAt: rejectedAt, RejectedBy: "admin", Reason: "Manually rejected"}
	requests.items[name] = &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), ResourceVersion: lo.ToPtr("4")},
		Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, name)},
		Status: &domain.EnrollmentRequestStatus{
			Approval:  &domain.EnrollmentRequestApprovalStatus{Approved: false, ApprovedAt: rejectedAt, ApprovedBy: "admin"},
			Rejection: rejection,
			Conditions: []domain.Condition{
				{Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse, Reason: "ManuallyRejected"},
				{Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue, Reason: "ManuallyRejected"},
			},
		},
	}
	var value any = domain.NewDeviceStatus()
	patch := domain.PatchRequest{{Op: "add", Path: "/spec/deviceStatus", Value: &value}}

	result, status := handler.PatchEnrollmentRequest(context.Background(), uuid.New(), name, patch)
	require.Equal(t, statusSuccessCode, status.Code, status.Message)
	require.NotNil(t, result.Status.Rejection)
	require.Equal(t, rejection.RejectedBy, result.Status.Rejection.RejectedBy)
	require.NotNil(t, result.Spec.DeviceStatus)
}

func TestCreateDeviceFromEnrollmentRequestOsMode(t *testing.T) {
	tests := []struct {
		name       string
		osMode     *domain.OsModeType
		wantCaps   bool
		wantOsMode *domain.OsModeType
	}{
		{
			name:       "When osMode is package it should set capabilities.osMode to package",
			osMode:     lo.ToPtr(domain.OsModePackage),
			wantCaps:   true,
			wantOsMode: lo.ToPtr(domain.OsModePackage),
		},
		{
			name:       "When osMode is image it should set capabilities.osMode to image",
			osMode:     lo.ToPtr(domain.OsModeImage),
			wantCaps:   true,
			wantOsMode: lo.ToPtr(domain.OsModeImage),
		},
		{
			name:     "When osMode is absent it should leave capabilities nil",
			osMode:   nil,
			wantCaps: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, fakeDevices, _, _ := newTestHandler(t)
			ctx := context.Background()
			orgId := uuid.New()
			deviceName := "osmode-test-device"

			er := &domain.EnrollmentRequest{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(deviceName)},
				Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR", OsMode: tt.osMode, DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
			}

			_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
			require.NoError(t, err)

			device, err := fakeDevices.Get(ctx, orgId, deviceName)
			require.NoError(t, err)
			require.NotNil(t, device.Status)

			if !tt.wantCaps {
				require.Nil(t, device.Status.Capabilities, "expected nil Capabilities for absent osMode")
			} else {
				require.NotNil(t, device.Status.Capabilities, "expected non-nil Capabilities")
				require.NotNil(t, device.Status.Capabilities.OsMode, "expected non-nil OsMode in Capabilities")
				require.Equal(t, *tt.wantOsMode, *device.Status.Capabilities.OsMode)
			}
		})
	}
}

func TestCreateDeviceFromEnrollmentRequestSystemInfo(t *testing.T) {
	t.Run("When DeviceStatus is nil it should create the device with empty systemInfo", func(t *testing.T) {
		h, _, fakeDevices, _, _ := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		deviceName := "no-status-device"

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR"},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.NoError(t, err)

		device, err := fakeDevices.Get(ctx, orgId, deviceName)
		require.NoError(t, err)
		require.NotNil(t, device.Status)
		id, found := device.Status.SystemInfo.Get("distroId")
		require.False(t, found)
		require.Empty(t, id)
		require.Equal(t, domain.DeviceLifecycleStatusEnrolled, device.Status.Lifecycle.Status)
	})

	t.Run("When systemInfo has distroId it should copy it onto the device", func(t *testing.T) {
		h, _, fakeDevices, _, _ := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		deviceName := "rhel9-device"

		enrollmentStatus := domain.NewDeviceStatus()
		enrollmentStatus.SystemInfo.AgentVersion = "v1.2.3"
		enrollmentStatus.SystemInfo.OperatingSystem = "linux"
		enrollmentStatus.SystemInfo.Set("distroId", "rhel")
		enrollmentStatus.SystemInfo.Set("distroVersion", "9.5 (Plow)")

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec: domain.EnrollmentRequestSpec{
				Csr:          "TestCSR",
				DeviceStatus: &enrollmentStatus,
			},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.NoError(t, err)

		device, err := fakeDevices.Get(ctx, orgId, deviceName)
		require.NoError(t, err)
		require.NotNil(t, device.Status)
		id, found := device.Status.SystemInfo.Get("distroId")
		require.True(t, found)
		require.Equal(t, "rhel", id)
		version, found := device.Status.SystemInfo.Get("distroVersion")
		require.True(t, found)
		require.Equal(t, "9.5 (Plow)", version)
		require.Equal(t, "v1.2.3", device.Status.SystemInfo.AgentVersion)
		require.Equal(t, "linux", device.Status.SystemInfo.OperatingSystem)
		require.Equal(t, domain.DeviceLifecycleStatusEnrolled, device.Status.Lifecycle.Status)
	})

	t.Run("When enrollment reports integrity verified it should still set integrity from TPM result", func(t *testing.T) {
		h, _, fakeDevices, _, _ := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		deviceName := "integrity-overlay-device"

		enrollmentStatus := domain.NewDeviceStatus()
		enrollmentStatus.Integrity = domain.DeviceIntegrityStatus{
			Status: domain.DeviceIntegrityStatusVerified,
		}
		enrollmentStatus.SystemInfo.Set("distroId", "rhel")
		enrollmentStatus.SystemInfo.Set("distroVersion", "9.5 (Plow)")

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec: domain.EnrollmentRequestSpec{
				Csr:          "TestCSR",
				DeviceStatus: &enrollmentStatus,
			},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.NoError(t, err)

		device, err := fakeDevices.Get(ctx, orgId, deviceName)
		require.NoError(t, err)
		require.Equal(t, domain.DeviceIntegrityStatusUnsupported, device.Status.Integrity.Status)
		id, found := device.Status.SystemInfo.Get("distroId")
		require.True(t, found)
		require.Equal(t, "rhel", id)
	})

	t.Run("When awaitingReconnect is set it should keep systemInfo and set awaiting reconnect summary", func(t *testing.T) {
		h, _, fakeDevices, _, _ := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		deviceName := "reconnect-device"

		enrollmentStatus := domain.NewDeviceStatus()
		enrollmentStatus.SystemInfo.Set("distroId", "rhel")
		enrollmentStatus.SystemInfo.Set("distroVersion", "10.0 (Coughlan)")

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{
				Name: lo.ToPtr(deviceName),
				Annotations: &map[string]string{
					domain.DeviceAnnotationAwaitingReconnect: "true",
				},
			},
			Spec: domain.EnrollmentRequestSpec{
				Csr:          "TestCSR",
				DeviceStatus: &enrollmentStatus,
			},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.NoError(t, err)

		device, err := fakeDevices.Get(ctx, orgId, deviceName)
		require.NoError(t, err)
		require.Equal(t, domain.DeviceSummaryStatusAwaitingReconnect, device.Status.Summary.Status)
		id, found := device.Status.SystemInfo.Get("distroId")
		require.True(t, found)
		require.Equal(t, "rhel", id)
		version, found := device.Status.SystemInfo.Get("distroVersion")
		require.True(t, found)
		require.Equal(t, "10.0 (Coughlan)", version)
		require.Equal(t, domain.DeviceLifecycleStatusEnrolled, device.Status.Lifecycle.Status)
	})
}

// TestCreateDeviceFromEnrollmentRequestNeverManaged is a regression guard for the deviceOnlyStore
// adapter's safety invariant: createDeviceFromEnrollmentRequest must never set Metadata.Owner on
// the device it builds. deviceOnlyStore only overrides Device() on its embedded nil store.Store;
// every other accessor panics if called. UpdateServiceSideStatus only calls fleet.Service.GetFleet
// when the device IsManaged() (i.e. has a non-nil Owner), so if this invariant
// were ever broken, this test would fail with a panic instead of a production nil-pointer panic.
func TestCreateDeviceFromEnrollmentRequestNeverManaged(t *testing.T) {
	h, _, fakeDevices, _, _ := newTestHandler(t)
	ctx := context.Background()
	orgId := uuid.New()

	er := &domain.EnrollmentRequest{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("regression-device")},
		Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR", DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
	}

	require.NotPanics(t, func() {
		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.NoError(t, err)
	})

	device, err := fakeDevices.Get(ctx, orgId, "regression-device")
	require.NoError(t, err)
	require.Nil(t, device.Metadata.Owner)
	require.False(t, device.IsManaged())
}

func TestCreateDeviceFromEnrollmentRequest(t *testing.T) {
	t.Run("When a device with the same name already exists it should refuse overwrite", func(t *testing.T) {
		h, _, fakeDevices, _, fakeEvents := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		name := "existing-device"

		existing := &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}
		existing.Status.Lifecycle.Status = "AlreadyEnrolled"
		fakeDevices.items[name] = existing

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR", DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "already exists and cannot be overwritten during enrollment request approval")

		stored, getErr := fakeDevices.Get(ctx, orgId, name)
		require.NoError(t, getErr)
		require.Equal(t, domain.DeviceLifecycleStatusType("AlreadyEnrolled"), stored.Status.Lifecycle.Status)
		require.Empty(t, fakeEvents.createdWithReason(domain.EventReasonResourceCreated))
	})

	t.Run("When approving enrollment it should create the device and publish a created event", func(t *testing.T) {
		h, requests, devices, _, events := newTestHandler(t)
		ctx := adminContext()
		orgID := uuid.New()
		name := "enrollment-created-device"
		requests.items[name] = &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: &name},
			Spec:     domain.EnrollmentRequestSpec{Csr: csrPEM(t, name), DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
		}
		_, status := h.ApproveEnrollmentRequest(ctx, orgID, name, domain.EnrollmentRequestApproval{Approved: true})
		require.Equal(t, statusSuccessCode, status.Code, status.Message)
		device, err := devices.Get(ctx, orgID, name)
		require.NoError(t, err)
		require.Nil(t, device.Status.EnrollmentCredential)
		require.Len(t, events.createdWithReason(domain.EventReasonResourceCreated), 1)
	})

	t.Run("When notify secret persistence fails it should not create the device or emit an event", func(t *testing.T) {
		h, _, fakeDevices, _, fakeEvents := newTestHandler(t)
		ctx := context.Background()
		orgId := uuid.New()
		name := "notify-secret-failure"
		h.ehPolicySvc = &fakePolicyService{policy: &domain.EnrollmentHookPolicy{
			Spec: domain.EnrollmentHookPolicySpec{
				AfterEnrolling: domain.EnrollmentHookStageSpec{
					ControlPlaneActions: &[]domain.EnrollmentHookHttpAction{{
						Url:  "https://hooks.example.com/notify",
						Auth: &domain.EnrollmentHookAuth{BearerToken: lo.ToPtr("bearer-token")},
					}},
				},
			},
		}}
		h.notifySecretsStore = &fakeNotifySecretsStore{createBatchErr: assert.AnError}

		er := &domain.EnrollmentRequest{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     domain.EnrollmentRequestSpec{Csr: "TestCSR", DeviceStatus: lo.ToPtr(domain.NewDeviceStatus())},
		}

		_, err := h.createDeviceFromEnrollmentRequest(ctx, orgId, er, nil)
		require.ErrorIs(t, err, assert.AnError)
		_, getErr := fakeDevices.Get(ctx, orgId, name)
		require.ErrorIs(t, getErr, flterrors.ErrResourceNotFound)
		require.Empty(t, fakeEvents.createdWithReason(domain.EventReasonResourceCreated))
	})
}

func TestGetEnrollmentConfigRestored(t *testing.T) {
	tests := []struct {
		name         string
		params       domain.GetEnrollmentConfigParams
		expectedCode int32
	}{
		{
			name:         "When no CSR is requested it should return the CA without a client certificate",
			expectedCode: statusSuccessCode,
		},
		{
			name:         "When the CSR name is invalid it should reject the request without config",
			params:       domain.GetEnrollmentConfigParams{Csr: lo.ToPtr("invalid name!")},
			expectedCode: statusBadRequestCode,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, _, _, _, _ := newTestHandler(t)
			result, status := handler.GetEnrollmentConfig(context.Background(), uuid.New(), test.params)
			require.Equal(t, test.expectedCode, status.Code)
			if test.expectedCode == statusBadRequestCode {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			require.NotEmpty(t, result.EnrollmentService.Service.CertificateAuthorityData)
			require.Empty(t, result.EnrollmentService.Authentication.ClientCertificateData)
		})
	}
}

func TestManuallyRejectedPredicate(t *testing.T) {
	rejected := &domain.EnrollmentRequest{Status: &domain.EnrollmentRequestStatus{
		Rejection: &domain.EnrollmentRequestRejectionStatus{RejectedAt: time.Now().UTC(), RejectedBy: "admin", Reason: "why"},
		Approval:  &domain.EnrollmentRequestApprovalStatus{Approved: false},
		Conditions: []domain.Condition{{
			Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse,
		}},
	}}
	require.True(t, manuallyRejected(rejected))

	overridden := &domain.EnrollmentRequest{Status: &domain.EnrollmentRequestStatus{
		Rejection: &domain.EnrollmentRequestRejectionStatus{RejectedAt: time.Now().UTC(), RejectedBy: "admin", Reason: "why"},
		Approval:  &domain.EnrollmentRequestApprovalStatus{Approved: true},
		Conditions: []domain.Condition{{
			Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue,
		}},
	}}
	require.False(t, manuallyRejected(overridden))

	require.False(t, manuallyRejected(&domain.EnrollmentRequest{Status: &domain.EnrollmentRequestStatus{}}))
	require.False(t, manuallyRejected(nil))
}
