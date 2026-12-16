package device

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/service/firmware"
	repository "github.com/flightctl/flightctl/internal/service/repository"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type renderedHTTPIdentity struct {
	device string
	org    string
}

func (i renderedHTTPIdentity) IsAgent() bool       { return true }
func (i renderedHTTPIdentity) GetUsername() string { return i.device }
func (i renderedHTTPIdentity) GetOrgID() string    { return i.org }

func TestRenderedHTTPResourcesArePrivate(t *testing.T) {
	org := uuid.New()
	const name = "device"
	descriptor := firmwarepolicy.Hash([]byte("descriptor"))
	for _, tc := range []struct {
		name            string
		identity        any
		consoleOnly     bool
		stale           bool
		legacy          bool
		nonFirmwareHTTP bool
		revisionChanged bool
		wantHTTP        bool
	}{
		{name: "When the ready device reads its render it should get HTTP credentials", identity: renderedHTTPIdentity{name, org.String()}, wantHTTP: true},
		{name: "When the ready device reads its render it should keep non firmware HTTP resources", identity: renderedHTTPIdentity{name, org.String()}, nonFirmwareHTTP: true, wantHTTP: true},
		{name: "When an operator reads the render it should omit HTTP credentials"},
		{name: "When the agent is for another device it should omit HTTP credentials", identity: renderedHTTPIdentity{"other", org.String()}},
		{name: "When the agent is in another organization it should omit HTTP credentials", identity: renderedHTTPIdentity{name, uuid.NewString()}},
		{name: "When the response is for a console it should omit HTTP credentials", identity: renderedHTTPIdentity{name, org.String()}, consoleOnly: true},
		{name: "When the target has changed it should omit stale HTTP credentials", identity: renderedHTTPIdentity{name, org.String()}, stale: true},
		{name: "When the device reports legacy readiness it should omit HTTP credentials", identity: renderedHTTPIdentity{name, org.String()}, legacy: true},
		{name: "When the profile revision changed it should omit HTTP credentials for the previous grant", identity: renderedHTTPIdentity{name, org.String()}, revisionChanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var target domain.FirmwareSpec
			require.NoError(t, json.Unmarshal([]byte(admissionFirmwareJSON), &target))
			resources, err := firmwaretransport.ConfigResources(firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{{
				Repository: "payload", URL: "https://firmware.example/orin", Auth: &firmwaretransport.Auth{Token: "http-credential-canary"},
			}}}, &target, descriptor)
			require.NoError(t, err)
			var registry domain.ConfigResource
			require.NoError(t, json.Unmarshal([]byte(`{"type":"registry","name":"registry:registry.example"}`), &registry))
			resources = append([]domain.ConfigResource{registry}, resources...)
			var otherHTTP domain.ConfigResource
			require.NoError(t, json.Unmarshal([]byte(`{"type":"http","name":"http:other","repository":"other","url":"https://other.example/","consumer":{"type":"application"}}`), &otherHTTP))
			if tc.nonFirmwareHTTP {
				resources = append(resources, otherHTTP)
			}
			if tc.stale {
				target.RetryGeneration = lo.ToPtr(int64(10))
			}
			revision := "lab"
			report := &domain.FirmwareStatus{Support: &domain.FirmwareSupportStatus{
				ApiVersion: 1, AcquisitionReady: lo.ToPtr(true), Profile: lo.ToPtr("orin"), ProfileRevision: &revision,
				Updaters: []domain.FirmwareSupportedUpdater{{
					Name: target.Updater.Name, Version: target.Updater.Version, DescriptorDigest: &descriptor,
				}},
			}}
			if tc.legacy {
				report.Support.AcquisitionReady = nil
			}
			if tc.revisionChanged {
				changed := "lab-2"
				report.Support.ProfileRevision = &changed
			}
			device := &domain.Device{Spec: &domain.DeviceSpec{Firmware: &target, ConfigResources: &resources}, Status: &domain.DeviceStatus{Firmware: report}}
			ctx := t.Context()
			if tc.identity != nil {
				ctx = context.WithValue(ctx, consts.IdentityCtxKey, tc.identity)
			}
			h := &DeviceServiceHandler{
				acquisition: []firmwarepolicy.AcquisitionAuthorization{{
					Organization: org.String(), Device: name, Profile: "orin", ProfileRevision: "lab", DescriptorDigest: descriptor,
				}},
			}
			h.filterRenderedHTTPResources(ctx, org, name, device, tc.consoleOnly)
			require.Contains(t, *device.Spec.ConfigResources, registry)
			if tc.nonFirmwareHTTP {
				require.Contains(t, *device.Spec.ConfigResources, otherHTTP)
			}
			data, err := json.Marshal(device)
			require.NoError(t, err)
			require.Equal(t, tc.wantHTTP, strings.Contains(string(data), "http-credential-canary"))
		})
	}
}

func TestFirmwareRenderRetriesUnavailableBackendAndHoldsDecommission(t *testing.T) {
	org := uuid.New()
	descriptor := admissionDescriptor()
	descriptor.DescriptorJSON = json.RawMessage(`{"name":"nvidia-orin","version":"0.1.0"}`)
	descriptor.AcquisitionContinuation = true
	descriptor.Protocol = 1
	descriptor.PrepareAccess = &firmwarepolicy.AccessGrant{NetworkRepositories: []string{"firmware-artifacts", "firmware-signatures"}}
	digest := firmwarepolicy.Hash(descriptor.DescriptorJSON)
	var intent domain.FirmwareSpec
	require.NoError(t, json.Unmarshal([]byte(admissionFirmwareJSON), &intent))
	target := &domain.Device{Spec: &domain.DeviceSpec{Firmware: &intent}, Status: &domain.DeviceStatus{Firmware: &domain.FirmwareStatus{
		BootID: "boot", ObservedAt: time.Now(), ReportSequence: lo.ToPtr(int64(1)),
		Support: &domain.FirmwareSupportStatus{ApiVersion: 1, AcquisitionReady: lo.ToPtr(true), Profile: lo.ToPtr("orin"), ProfileRevision: lo.ToPtr("lab"),
			Updaters: []domain.FirmwareSupportedUpdater{{Name: descriptor.Name, Version: descriptor.Version, Protocol: 1, DescriptorDigest: &digest}}},
	}}}
	repos := &renderedFirmwareRepositories{t: t}
	provider := newRecordingDescriptors(descriptor)
	var logs strings.Builder
	logger := logrus.New()
	logger.SetOutput(&logs)
	h := &DeviceServiceHandler{log: logger, descriptors: provider, acquisition: []firmwarepolicy.AcquisitionAuthorization{
		{Organization: org.String(), Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest},
	}, repositoryService: repos}

	provider.err = errors.New("catalog failed")
	_, ready, err := h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.ErrorIs(t, err, firmware.ErrFirmwareTransportBackendUnavailable)
	require.False(t, ready)
	provider.err = nil
	repos.outage = true
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.ErrorIs(t, err, firmware.ErrFirmwareTransportBackendUnavailable)
	require.False(t, ready)
	repos.outage = false
	repos.missing = true
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, logs.String(), "firmware Repository transport is unavailable")
	require.NotContains(t, logs.String(), "old-canary")
	repos.missing = false
	data, ready, err := h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.True(t, ready)
	encoded, err := json.Marshal(data)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "firmware-signatures")

	target.Spec.Decommissioning = &domain.DeviceDecommission{}
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.False(t, ready)
}

func TestFirmwareRenderSurfacesMissingRepositoryService(t *testing.T) {
	org := uuid.New()
	descriptor := admissionDescriptor()
	descriptor.DescriptorJSON = json.RawMessage(`{"name":"nvidia-orin","version":"0.1.0"}`)
	descriptor.AcquisitionContinuation = true
	descriptor.Protocol = 1
	descriptor.PrepareAccess = &firmwarepolicy.AccessGrant{NetworkRepositories: []string{"firmware-artifacts", "firmware-signatures"}}
	digest := firmwarepolicy.Hash(descriptor.DescriptorJSON)
	var intent domain.FirmwareSpec
	require.NoError(t, json.Unmarshal([]byte(admissionFirmwareJSON), &intent))
	target := &domain.Device{Spec: &domain.DeviceSpec{Firmware: &intent}, Status: &domain.DeviceStatus{Firmware: &domain.FirmwareStatus{
		BootID: "boot", ObservedAt: time.Now(), ReportSequence: lo.ToPtr(int64(1)),
		Support: &domain.FirmwareSupportStatus{ApiVersion: 1, AcquisitionReady: lo.ToPtr(true), Profile: lo.ToPtr("orin"), ProfileRevision: lo.ToPtr("lab"),
			Updaters: []domain.FirmwareSupportedUpdater{{Name: descriptor.Name, Version: descriptor.Version, Protocol: 1, DescriptorDigest: &digest}}},
	}}}
	h := &DeviceServiceHandler{descriptors: newRecordingDescriptors(descriptor), acquisition: []firmwarepolicy.AcquisitionAuthorization{
		{Organization: org.String(), Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest},
	}}
	_, ready, err := h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.ErrorIs(t, err, firmware.ErrFirmwareTransportNotConfigured)
	require.False(t, ready)
}

func TestClearRenderedHTTPResourcesKeepsTheAdmittedRender(t *testing.T) {
	target := &domain.FirmwareSpec{}
	resources, err := firmwaretransport.ConfigResources(firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{{
		Repository: "payload", URL: "https://firmware.example/", Auth: &firmwaretransport.Auth{Token: "withdrawn-canary"},
	}}}, target, firmwarepolicy.Hash([]byte("descriptor")))
	require.NoError(t, err)
	var registry domain.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(`{"type":"registry","name":"registry:registry.example"}`), &registry))
	data, err := json.Marshal(append([]domain.ConfigResource{registry}, resources...))
	require.NoError(t, err)
	stored := &devicestore.DeviceRendered{ConfigResources: string(data), OsImage: "registry.example/os:admitted", Applications: "[]"}
	mutation := &devicestore.DeviceMutation{
		Device: &domain.Device{Metadata: domain.ObjectMeta{Annotations: &map[string]string{domain.DeviceAnnotationRenderedVersion: "3"}}, Status: &domain.DeviceStatus{}},
		StoredRendered: func() (*devicestore.DeviceRendered, error) {
			return stored, nil
		},
	}
	version, err := clearRenderedHTTPResources(mutation)
	require.NoError(t, err)
	require.Equal(t, "4", version)
	require.Equal(t, stored.OsImage, mutation.Rendered.OsImage)
	require.Equal(t, stored.Applications, mutation.Rendered.Applications)
	require.Contains(t, mutation.Rendered.ConfigResources, "registry:registry.example")
	require.NotContains(t, mutation.Rendered.ConfigResources, "withdrawn-canary")
}

// renderedFirmwareRepositories is a repository.Service test double for the
// rendered transport path. Only GetRepository is used.
type renderedFirmwareRepositories struct {
	repository.Service
	t       *testing.T
	missing bool
	outage  bool
}

func (r *renderedFirmwareRepositories) GetRepository(_ context.Context, _ uuid.UUID, name string) (*domain.Repository, domain.Status) {
	if r.missing {
		return nil, domain.StatusResourceNotFound(domain.RepositoryKind, name)
	}
	if r.outage {
		return nil, domain.StatusServiceUnavailable("backend is unavailable")
	}
	repo := &domain.Repository{Metadata: domain.ObjectMeta{Name: &name}}
	require.NoError(r.t, repo.Spec.FromHttpRepoSpec(domain.HttpRepoSpec{Type: domain.HttpRepoSpecTypeHttp, Url: "https://firmware.example/" + name}))
	return repo, domain.StatusOK()
}
