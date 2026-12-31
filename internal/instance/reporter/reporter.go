package reporter

import (
	"context"
	"crypto"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/projection"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	flightctlcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/version"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"
)

var ErrUnsupportedVersion = errors.New("unsupported instance protocol version")

type Dependencies struct {
	Store instancestore.Store
	// ReportStore is the child-side report persistence. It is optional for
	// embedders that only need registration and heartbeats; when nil the
	// reporter uses Store if it implements DeviceReportStore.
	ReportStore   instancestore.DeviceReportStore
	Organizations organizationservice.Service
	Clients       ClientFactory
	Clock         clock.Clock
	Rand          *rand.Rand
	Log           logrus.FieldLogger
}

type Reporter struct {
	cfg                     Config
	deps                    Dependencies
	registeredOrganizations []*instancev1.ProposedOrganization

	grantMu       sync.RWMutex
	grants        map[string]string
	grantRevision uint64
	grantChanged  chan struct{}
	sequence      uint64
	instanceID    string

	projectionOnce sync.Once
	projection     *projection.Builder
	refusals       map[string]*reportRefusal
}

func New(cfg Config, deps Dependencies) (*Reporter, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("instance store is required")
	}
	if deps.Organizations == nil {
		return nil, fmt.Errorf("organization service is required")
	}
	if deps.Clients == nil {
		return nil, fmt.Errorf("instance client factory is required")
	}
	if deps.Clock == nil {
		return nil, fmt.Errorf("clock is required")
	}
	if deps.Rand == nil {
		return nil, fmt.Errorf("random source is required")
	}
	if deps.Log == nil {
		return nil, fmt.Errorf("logger is required")
	}

	if cfg.ReportInterval <= 0 {
		cfg.ReportInterval = defaultReportInterval
	}
	if cfg.ApprovalPoll.BaseDelay == 0 {
		cfg.ApprovalPoll = defaultApprovalPollConfig()
	}
	if cfg.ReportPoll.BaseDelay == 0 {
		cfg.ReportPoll = defaultReportPollConfig(cfg.ReportInterval)
	}
	if cfg.ApprovalPoll.Rand == nil {
		cfg.ApprovalPoll.Rand = deps.Rand
	}
	if cfg.ReportPoll.Rand == nil {
		cfg.ReportPoll.Rand = deps.Rand
	}
	if err := validatePollConfig("approval", &cfg.ApprovalPoll); err != nil {
		return nil, err
	}
	if err := validatePollConfig("report", &cfg.ReportPoll); err != nil {
		return nil, err
	}

	return &Reporter{
		cfg:          cfg,
		deps:         deps,
		grants:       make(map[string]string),
		grantChanged: make(chan struct{}, 1),
		refusals:     make(map[string]*reportRefusal),
	}, nil
}

func (r *Reporter) EnsureIdentity(ctx context.Context) (*model.InstanceIdentity, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/instance/reporter", "EnsureIdentity")
	defer span.End()

	identity, err := r.deps.Store.GetIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if identity != nil {
		return identity, nil
	}

	identity, err = newInstanceIdentity()
	if err != nil {
		return nil, err
	}
	if err := r.deps.Store.CreateIdentity(ctx, identity); err != nil {
		return nil, err
	}
	return identity, nil
}

func newInstanceIdentity() (*model.InstanceIdentity, error) {
	instanceID := uuid.New()
	_, privateKey, err := flightctlcrypto.NewKeyPair()
	if err != nil {
		return nil, fmt.Errorf("generate instance key: %w", err)
	}
	keyPEM, err := flightctlcrypto.PEMEncodeKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("encode instance key: %w", err)
	}
	signer, ok := privateKey.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("instance key cannot sign the CSR")
	}
	csr, err := flightctlcrypto.MakeCSR(signer, "instance:"+instanceID.String())
	if err != nil {
		return nil, fmt.Errorf("create instance CSR: %w", err)
	}
	return &model.InstanceIdentity{
		InstanceID: instanceID,
		PrivateKey: string(keyPEM),
		CSR:        csr,
	}, nil
}

func (r *Reporter) Register(ctx context.Context) (*instancev1.RegisterResponse, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/instance/reporter", "Register")
	defer span.End()

	identity, err := r.EnsureIdentity(ctx)
	if err != nil {
		return nil, err
	}
	client, err := r.newClient(ctx)
	if err != nil {
		return nil, err
	}
	defer r.closeClient(client)
	return r.registerWithClient(ctx, identity, client)
}

func (r *Reporter) newClient(ctx context.Context) (Client, error) {
	client, err := r.deps.Clients.NewClient(r.cfg.ParentURL, r.cfg.CABundle, r.cfg.BootstrapCertificate)
	if err != nil {
		r.recordError(ctx, "ClientConfiguration", err)
		return nil, err
	}
	return client, nil
}

func (r *Reporter) closeClient(client Client) {
	if err := client.Close(); err != nil {
		r.deps.Log.WithError(err).Debug("Failed to close instance client")
	}
}

func (r *Reporter) registerWithClient(ctx context.Context, identity *model.InstanceIdentity, client Client) (*instancev1.RegisterResponse, error) {
	state, err := r.loadState(ctx, identity)
	if err != nil {
		return nil, err
	}
	state.Configured = r.cfg.Enabled
	state.State = domain.ParentConnectionStatePending
	state.InstanceID = identity.InstanceID
	state.DisplayName = r.cfg.DisplayName
	state.ParentURL = r.cfg.ParentURL
	state.ReportIntervalSeconds = int(durationSeconds(r.cfg.ReportInterval))
	state.Organizations.Data = nil
	if err := r.deps.Store.SaveExportState(ctx, state); err != nil {
		return nil, err
	}

	organizations, err := r.proposedOrganizations(ctx)
	if err != nil {
		r.recordError(ctx, "OrganizationsUnavailable", err)
		return nil, err
	}

	resp, err := client.Register(ctx, &instancev1.RegisterRequest{
		InstanceId:     identity.InstanceID.String(),
		CsrPem:         string(identity.CSR),
		DisplayName:    r.cfg.DisplayName,
		ProductVersion: version.Get().String(),
		CadenceSeconds: durationSeconds(r.cfg.ReportInterval),
		Organizations:  organizations,
	})
	if err != nil {
		return nil, r.recordRPCError(ctx, err)
	}
	r.registeredOrganizations = cloneOrganizations(organizations)
	if err := r.clearError(ctx); err != nil {
		return nil, err
	}
	return resp, nil
}

func (r *Reporter) registerWithRetry(ctx context.Context, identity *model.InstanceIdentity, client Client) error {
	for attempt := 1; ; attempt++ {
		_, err := r.registerWithClient(ctx, identity, client)
		if err == nil {
			return nil
		}
		if isTerminalRegistrationError(err) {
			return err
		}
		if err := r.wait(ctx, r.approvalDelay(attempt)); err != nil {
			return err
		}
	}
}

func isTerminalRegistrationError(err error) bool {
	if errors.Is(err, ErrUnsupportedVersion) {
		return true
	}
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument:
		return true
	default:
		return false
	}
}

func (r *Reporter) WaitForApproval(ctx context.Context) (*instancev1.GetRegistrationResponse, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/instance/reporter", "WaitForApproval")
	defer span.End()

	identity, err := r.ensureIdentityWithRetry(ctx)
	if err != nil {
		return nil, err
	}
	client, err := r.newClient(ctx)
	if err != nil {
		return nil, err
	}
	defer r.closeClient(client)

	if err := r.registerWithRetry(ctx, identity, client); err != nil {
		return nil, err
	}

	for attempt := 1; ; attempt++ {
		delay := r.approvalDelay(attempt)
		if err := r.wait(ctx, delay); err != nil {
			return nil, err
		}

		organizations, orgErr := r.proposedOrganizations(ctx)
		if orgErr != nil {
			r.recordError(ctx, "OrganizationsUnavailable", orgErr)
		} else if !sameOrganizations(organizations, r.registeredOrganizations) {
			if err := r.registerWithRetry(ctx, identity, client); err != nil {
				return nil, err
			}
			attempt = 0
			continue
		}

		resp, err := client.GetRegistration(ctx, &instancev1.GetRegistrationRequest{
			InstanceId: identity.InstanceID.String(),
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			switch status.Code(err) {
			case codes.NotFound:
				if registerErr := r.registerWithRetry(ctx, identity, client); registerErr != nil {
					return nil, registerErr
				}
				attempt = 0
				continue
			case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.FailedPrecondition:
				if recordErr := r.recordRPCError(ctx, err); recordErr != nil {
					r.deps.Log.WithError(recordErr).Debug("Recorded transient registration RPC failure; retrying")
				}
				continue
			default:
				return nil, r.recordRPCError(ctx, err)
			}
		}

		switch resp.GetState() {
		case instancev1.RegistrationState_REGISTRATION_STATE_PENDING,
			instancev1.RegistrationState_REGISTRATION_STATE_UNSPECIFIED:
			if orgErr == nil {
				if err := r.retryStoreOperation(ctx, "clear instance reporting error", func() error {
					return r.clearError(ctx)
				}); err != nil {
					return nil, err
				}
			}
			continue
		case instancev1.RegistrationState_REGISTRATION_STATE_APPROVED:
			if err := r.acceptCertificate(ctx, identity, resp.GetCertificatePem()); err != nil {
				return nil, err
			}
			return resp, nil
		case instancev1.RegistrationState_REGISTRATION_STATE_REJECTED:
			if err := r.rejectRegistration(ctx, resp.GetReason()); err != nil {
				return nil, err
			}
			return resp, nil
		default:
			err := fmt.Errorf("unsupported registration state %s", resp.GetState())
			r.recordError(ctx, "RegistrationState", err)
			return nil, err
		}
	}
}

func (r *Reporter) Run(ctx context.Context) error {
	ctx, span := tracing.StartSpan(ctx, "flightctl/instance/reporter", "Run")
	defer span.End()

	return r.run(ctx)
}

func (r *Reporter) proposedOrganizations(ctx context.Context) ([]*instancev1.ProposedOrganization, error) {
	if r.deps.Organizations == nil {
		return nil, nil
	}
	orgList, status := r.deps.Organizations.ListAllOrganizations(ctx, domain.ListOrganizationsParams{})
	if status.Code < 200 || status.Code >= 300 {
		return nil, fmt.Errorf("list organizations: %s", status.Message)
	}
	if orgList == nil {
		return nil, nil
	}

	organizations := make([]*instancev1.ProposedOrganization, 0, len(orgList.Items))
	for _, org := range orgList.Items {
		if org.Metadata.Name == nil || *org.Metadata.Name == "" {
			continue
		}
		displayName := *org.Metadata.Name
		if org.Spec != nil && org.Spec.DisplayName != nil && *org.Spec.DisplayName != "" {
			displayName = *org.Spec.DisplayName
		}
		organizations = append(organizations, &instancev1.ProposedOrganization{
			Id:          *org.Metadata.Name,
			DisplayName: displayName,
		})
	}
	return organizations, nil
}

func cloneOrganizations(organizations []*instancev1.ProposedOrganization) []*instancev1.ProposedOrganization {
	if len(organizations) == 0 {
		return nil
	}
	cloned := make([]*instancev1.ProposedOrganization, 0, len(organizations))
	for _, organization := range organizations {
		if organization == nil {
			continue
		}
		cloned = append(cloned, &instancev1.ProposedOrganization{
			Id:          organization.GetId(),
			DisplayName: organization.GetDisplayName(),
		})
	}
	return cloned
}

func sameOrganizations(a, b []*instancev1.ProposedOrganization) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, organization := range a {
		key := organization.GetId() + "\x00" + organization.GetDisplayName()
		counts[key]++
	}
	for _, organization := range b {
		key := organization.GetId() + "\x00" + organization.GetDisplayName()
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

func (r *Reporter) acceptCertificate(ctx context.Context, identity *model.InstanceIdentity, certificatePEM string) error {
	if certificatePEM == "" {
		err := fmt.Errorf("approved registration contains no certificate")
		r.recordError(ctx, "CertificateInvalid", err)
		return err
	}
	if _, err := tls.X509KeyPair([]byte(certificatePEM), []byte(identity.PrivateKey)); err != nil {
		err := fmt.Errorf("approved certificate does not match instance key: %w", err)
		r.recordError(ctx, "CertificateInvalid", err)
		return err
	}
	certificate, err := flightctlcrypto.ParsePEMCertificate([]byte(certificatePEM))
	if err != nil {
		r.recordError(ctx, "CertificateInvalid", err)
		return err
	}
	expectedCommonName := "instance:" + identity.InstanceID.String()
	if certificate.Subject.CommonName != expectedCommonName {
		err := fmt.Errorf("approved certificate common name %q does not match %q", certificate.Subject.CommonName, expectedCommonName)
		r.recordError(ctx, "CertificateInvalid", err)
		return err
	}
	if err := r.retryStoreOperation(ctx, "store approved instance certificate", func() error {
		return r.deps.Store.UpdateIdentityCertificate(ctx, identity.ID, identity.CSR, []byte(certificatePEM))
	}); err != nil {
		return err
	}
	identity.Certificate = []byte(certificatePEM)

	var state *model.InstanceExportState
	if err := r.retryStoreOperation(ctx, "load approved instance state", func() error {
		var err error
		state, err = r.loadState(ctx, identity)
		return err
	}); err != nil {
		return err
	}
	state.Configured = true
	state.State = domain.ParentConnectionStateDisconnected
	state.CertificateExpirationTime = &certificate.NotAfter
	state.LastErrorTime = nil
	state.LastErrorReason = ""
	state.LastErrorMessage = ""
	return r.retryStoreOperation(ctx, "persist approved instance state", func() error {
		return r.deps.Store.SaveExportState(ctx, state)
	})
}

func (r *Reporter) rejectRegistration(ctx context.Context, reason string) error {
	identity, err := r.ensureIdentityWithRetry(ctx)
	if err != nil {
		return err
	}
	var state *model.InstanceExportState
	if err := r.retryStoreOperation(ctx, "load rejected instance state", func() error {
		var err error
		state, err = r.loadState(ctx, identity)
		return err
	}); err != nil {
		return err
	}
	now := r.deps.Clock.Now()
	state.Configured = true
	state.State = domain.ParentConnectionStateRejected
	state.Organizations.Data = nil
	state.CertificateExpirationTime = nil
	state.LastErrorTime = &now
	state.LastErrorReason = reason
	state.LastErrorMessage = reason
	return r.retryStoreOperation(ctx, "persist rejected instance state", func() error {
		return r.deps.Store.SaveExportState(ctx, state)
	})
}

func (r *Reporter) loadState(ctx context.Context, identity *model.InstanceIdentity) (*model.InstanceExportState, error) {
	state, err := r.deps.Store.GetExportState(ctx)
	if err != nil {
		return nil, err
	}
	if state == nil {
		state = &model.InstanceExportState{ID: model.InstanceExportStateRowID}
	}
	if identity != nil {
		state.InstanceID = identity.InstanceID
	}
	return state, nil
}

func (r *Reporter) clearError(ctx context.Context) error {
	state, err := r.deps.Store.GetExportState(ctx)
	if err != nil {
		return err
	}
	if state == nil {
		return nil
	}
	state.LastErrorTime = nil
	state.LastErrorReason = ""
	state.LastErrorMessage = ""
	return r.deps.Store.SaveExportState(ctx, state)
}

func (r *Reporter) recordRPCError(ctx context.Context, rpcErr error) error {
	if status.Code(rpcErr) == codes.Unimplemented {
		unsupported, ok := unsupportedVersionFromError(rpcErr)
		if !ok {
			unsupported = nil
		}
		message := "the parent does not support the requested instance protocol version"
		if unsupported != nil {
			message = fmt.Sprintf("requested protocol version %q is not supported; supported versions: %v", unsupported.GetRequestedVersion(), unsupported.GetSupportedVersions())
		}
		r.recordError(ctx, "UnsupportedVersion", errors.New(message))
		return fmt.Errorf("%w: %s: %w", ErrUnsupportedVersion, message, rpcErr)
	}
	reason := status.Code(rpcErr).String()
	if reason == codes.OK.String() {
		reason = "RPCError"
	}
	r.recordError(ctx, reason, rpcErr)
	return rpcErr
}

func (r *Reporter) recordError(ctx context.Context, reason string, recordErr error) {
	if ctx.Err() != nil {
		return
	}
	identity, err := r.deps.Store.GetIdentity(ctx)
	if err != nil {
		r.deps.Log.WithError(err).Error("failed to load instance identity while recording an error")
		return
	}
	state, err := r.loadState(ctx, identity)
	if err != nil {
		r.deps.Log.WithError(err).Error("failed to load instance state while recording an error")
		return
	}
	now := r.deps.Clock.Now()
	state.Configured = r.cfg.Enabled
	if state.State == "" {
		state.State = domain.ParentConnectionStatePending
	}
	state.ParentURL = r.cfg.ParentURL
	state.DisplayName = r.cfg.DisplayName
	state.ReportIntervalSeconds = int(durationSeconds(r.cfg.ReportInterval))
	state.LastErrorTime = &now
	state.LastErrorReason = reason
	state.LastErrorMessage = recordErr.Error()
	if err := r.deps.Store.SaveExportState(ctx, state); err != nil {
		r.deps.Log.WithError(err).Error("failed to persist instance reporting error")
	}
}

func (r *Reporter) approvalDelay(attempt int) time.Duration {
	delay := poll.CalculateBackoffDelay(&r.cfg.ApprovalPoll, attempt)
	if r.cfg.ApprovalPoll.MaxDelay > 0 && delay > r.cfg.ApprovalPoll.MaxDelay {
		return r.cfg.ApprovalPoll.MaxDelay
	}
	return delay
}

func (r *Reporter) wait(ctx context.Context, delay time.Duration) error {
	timer := r.deps.Clock.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C():
		return nil
	}
}

func (r *Reporter) retryStoreOperation(ctx context.Context, operation string, operationFn func() error) error {
	for attempt := 1; ; attempt++ {
		err := operationFn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.deps.Log.WithError(err).Warnf("Failed to %s; retrying", operation)
		if waitErr := r.wait(ctx, r.reportDelay(attempt)); waitErr != nil {
			return waitErr
		}
	}
}

func (r *Reporter) ensureIdentityWithRetry(ctx context.Context) (*model.InstanceIdentity, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/instance/reporter", "EnsureIdentity")
	defer span.End()

	var identity *model.InstanceIdentity
	if err := r.retryStoreOperation(ctx, "load instance identity", func() error {
		var err error
		identity, err = r.deps.Store.GetIdentity(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	if identity != nil {
		return identity, nil
	}

	identity, err := newInstanceIdentity()
	if err != nil {
		return nil, err
	}
	if err := r.retryStoreOperation(ctx, "create instance identity", func() error {
		return r.deps.Store.CreateIdentity(ctx, identity)
	}); err != nil {
		return nil, err
	}
	return identity, nil
}

func (r *Reporter) getIdentityWithRetry(ctx context.Context) (*model.InstanceIdentity, error) {
	var identity *model.InstanceIdentity
	err := r.retryStoreOperation(ctx, "load instance identity", func() error {
		var err error
		identity, err = r.deps.Store.GetIdentity(ctx)
		return err
	})
	return identity, err
}

func (r *Reporter) ensureConfiguredStateWithRetry(ctx context.Context, identity *model.InstanceIdentity) error {
	return r.retryStoreOperation(ctx, "persist configured instance state", func() error {
		return r.ensureConfiguredState(ctx, identity)
	})
}

func unsupportedVersionFromError(err error) (*instancev1.UnsupportedVersion, bool) {
	if status.Code(err) != codes.Unimplemented {
		return nil, false
	}
	for _, detail := range status.Convert(err).Details() {
		if unsupported, ok := detail.(*instancev1.UnsupportedVersion); ok {
			return unsupported, true
		}
	}
	return nil, false
}

func durationSeconds(duration time.Duration) uint32 {
	seconds := duration / time.Second
	if seconds <= 0 {
		return 0
	}
	if seconds > time.Duration(math.MaxUint32) {
		return math.MaxUint32
	}
	return uint32(seconds)
}
