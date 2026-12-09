package device

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestMatchesFirmwareTransportRejectsCredentialChanges(t *testing.T) {
	makeSnapshot := func(token string) *common.FirmwareTransportSnapshot {
		binding, err := firmwaretransport.Canonicalize(firmwaretransport.Binding{
			APIVersion: firmwaretransport.Version,
			Sources: []firmwaretransport.Source{{
				Repository: "payload",
				URL:        "https://firmware.example/orin",
				Auth:       &firmwaretransport.Auth{Token: token},
			}},
		})
		require.NoError(t, err)
		return &common.FirmwareTransportSnapshot{IntentDigest: "intent", DescriptorDigest: "descriptor", Binding: binding}
	}

	admitted := makeSnapshot("old-canary")
	require.False(t, matchesFirmwareTransport(admitted, makeSnapshot("new-canary")))
	require.True(t, matchesFirmwareTransport(admitted, makeSnapshot("old-canary")))
}

func TestAcquisitionAdmissionRequiresCurrentReport(t *testing.T) {
	org := uuid.New()
	descriptor := json.RawMessage(`{"name":"nvidia","version":"1"}`)
	digest := firmwarepolicy.Hash(descriptor)
	for _, test := range []struct {
		name string
		edit func(*domain.FirmwareStatus, *AgentRenderedDeviceParams)
		ok   bool
	}{
		{"When the qualified boot reports acquisition readiness it should admit preparation", func(*domain.FirmwareStatus, *AgentRenderedDeviceParams) {}, true},
		{"When the agent reports legacy readiness it should stay held", func(s *domain.FirmwareStatus, _ *AgentRenderedDeviceParams) {
			s.Support.ApiVersion, s.Support.AcquisitionReady = 1, nil
		}, false},
		{"When the agent omits firmware readiness it should stay held", func(s *domain.FirmwareStatus, _ *AgentRenderedDeviceParams) {
			s.Support = nil
		}, false},
		{"When the server has a newer report it should stay held", func(s *domain.FirmwareStatus, _ *AgentRenderedDeviceParams) {
			s.ReportSequence = lo.ToPtr(int64(2))
		}, false},
		{"When the request omits boot identity it should stay held", func(_ *domain.FirmwareStatus, p *AgentRenderedDeviceParams) {
			p.FirmwareBootID = nil
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := &domain.FirmwareStatus{
				BootID: "qualified-boot", ObservedAt: time.Now(), ReportSequence: lo.ToPtr(int64(1)),
				Support: &domain.FirmwareSupportStatus{ApiVersion: 2, AcquisitionReady: lo.ToPtr(true), Profile: lo.ToPtr("orin"), ProfileRevision: lo.ToPtr("qualification-1")},
			}
			params := AgentRenderedDeviceParams{FirmwareBootID: lo.ToPtr("qualified-boot"), FirmwareReportSequence: lo.ToPtr(int64(1))}
			test.edit(status, &params)
			device := &domain.Device{Status: &domain.DeviceStatus{Firmware: status}}
			require.Equal(t, test.ok, matchesAcquisitionReport(storedFirmwareStatus(device), params) && reportsAcquisitionReady(status))
			h := &DeviceServiceHandler{acquisition: []firmwarepolicy.AcquisitionAuthorization{
				{Organization: org.String(), Device: "device", Profile: "orin", ProfileRevision: "qualification-1", DescriptorDigest: digest},
			}}
			ready, err := h.acquisitionReady(t.Context(), org, "device", device)
			require.NoError(t, err)
			require.False(t, ready, "a readiness report alone grants no acquisition authority")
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
		Support: &domain.FirmwareSupportStatus{ApiVersion: 2, AcquisitionReady: lo.ToPtr(true), Profile: lo.ToPtr("orin"), ProfileRevision: lo.ToPtr("qualification"),
			Updaters: []domain.FirmwareSupportedUpdater{{Name: descriptor.Name, Version: descriptor.Version, Protocol: 1, DescriptorDigest: &digest}}},
	}}}
	var missing bool
	var outage bool
	provider := newRecordingDescriptors(descriptor)
	var logs strings.Builder
	logger := logrus.New()
	logger.SetOutput(&logs)
	h := &DeviceServiceHandler{log: logger, descriptors: provider, acquisition: []firmwarepolicy.AcquisitionAuthorization{
		{Organization: org.String(), Device: "device", Profile: "orin", ProfileRevision: "qualification", DescriptorDigest: digest},
	}, getRepository: func(_ context.Context, _ uuid.UUID, name string) (*domain.Repository, domain.Status) {
		if missing {
			return nil, domain.StatusResourceNotFound(domain.RepositoryKind, name)
		}
		if outage {
			return nil, domain.StatusServiceUnavailable("backend is unavailable")
		}
		repo := &domain.Repository{Metadata: domain.ObjectMeta{Name: &name}}
		require.NoError(t, repo.Spec.FromHttpRepoSpec(domain.HttpRepoSpec{Type: domain.HttpRepoSpecTypeHttp, Url: "https://firmware.example/" + name}))
		return repo, domain.StatusOK()
	}}

	provider.err = errors.New("catalog failed")
	_, ready, err := h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.ErrorIs(t, err, common.ErrFirmwareTransportBackendUnavailable)
	require.False(t, ready)
	provider.err = nil
	outage = true
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.ErrorIs(t, err, common.ErrFirmwareTransportBackendUnavailable)
	require.False(t, ready)
	outage = false
	missing = true
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, logs.String(), "firmware Repository transport is unavailable")
	require.NotContains(t, logs.String(), "old-canary")
	missing = false
	data, ready, err := h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Contains(t, string(data), "firmware-signatures")

	target.Spec.Decommissioning = &domain.DeviceDecommission{}
	_, ready, err = h.renderFirmwareTransport(t.Context(), org, "device", target)
	require.NoError(t, err)
	require.False(t, ready)
}
