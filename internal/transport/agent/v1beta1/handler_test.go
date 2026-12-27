package agenttransportv1beta1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/certificatesigningrequest"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestAgentResponsesContainNoUIDs(t *testing.T) {
	const name = "device"
	org := uuid.New()
	agent := middleware.NewAgentIdentity(name, org.String(), name, time.Now().Add(time.Hour))
	enrollment := &middleware.EnrollmentIdentity{}

	metadata := domain.ObjectMeta{
		Name:     lo.ToPtr(name),
		Owner:    util.SetResourceOwner(domain.DeviceKind, name),
		Uid:      lo.ToPtr("uid"),
		OwnerUid: lo.ToPtr("owner-uid"),
	}
	storedDevice := &domain.Device{Metadata: metadata}
	storedEnrollment := &domain.EnrollmentRequest{Metadata: metadata, Status: &domain.EnrollmentRequestStatus{
		Conditions: []domain.Condition{}, EnrollmentCertificateName: lo.ToPtr("credential"), EnrollmentCertificateUid: lo.ToPtr("credential-uid"),
		EnrollmentPolicyName: lo.ToPtr("policy"), EnrollmentPolicyUid: lo.ToPtr("policy-uid"),
	}}
	storedCSR := &domain.CertificateSigningRequest{Metadata: metadata, Status: &domain.CertificateSigningRequestStatus{Conditions: []domain.Condition{}}}

	tests := []struct {
		name     string
		identity any
		body     string
		expect   func(*device.MockService, *enrollmentrequest.MockService, *certificatesigningrequest.MockService)
		call     func(*AgentTransportHandler, http.ResponseWriter, *http.Request)
	}{
		{
			name:     "When a rendered device is read it should contain no UIDs",
			identity: agent,
			expect: func(d *device.MockService, _ *enrollmentrequest.MockService, _ *certificatesigningrequest.MockService) {
				d.EXPECT().GetRenderedDevice(gomock.Any(), org, name, gomock.Any()).Return(storedDevice, domain.StatusOK())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.GetRenderedDevice(w, r, name, api.GetRenderedDeviceParams{})
			},
		},
		{
			name:     "When a device status is replaced it should contain no UIDs",
			identity: agent,
			body:     `{}`,
			expect: func(d *device.MockService, _ *enrollmentrequest.MockService, _ *certificatesigningrequest.MockService) {
				d.EXPECT().ReplaceDeviceStatus(gomock.Any(), org, name, gomock.Any(), true).Return(storedDevice, domain.StatusOK())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.ReplaceDeviceStatus(w, r, name)
			},
		},
		{
			name:     "When a device status is patched it should contain no UIDs",
			identity: agent,
			body:     `[]`,
			expect: func(d *device.MockService, _ *enrollmentrequest.MockService, _ *certificatesigningrequest.MockService) {
				d.EXPECT().PatchDeviceStatus(gomock.Any(), org, name, gomock.Any(), true).Return(storedDevice, domain.StatusOK())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.PatchDeviceStatus(w, r, name)
			},
		},
		{
			name:     "When an enrollment request is created it should contain no UIDs",
			identity: enrollment,
			body:     `{}`,
			expect: func(_ *device.MockService, e *enrollmentrequest.MockService, _ *certificatesigningrequest.MockService) {
				e.EXPECT().CreateEnrollmentRequest(gomock.Any(), org, gomock.Any()).Return(storedEnrollment, domain.StatusCreated())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.CreateEnrollmentRequest(w, r)
			},
		},
		{
			name:     "When an enrollment request is read it should contain no UIDs",
			identity: enrollment,
			expect: func(_ *device.MockService, e *enrollmentrequest.MockService, _ *certificatesigningrequest.MockService) {
				e.EXPECT().GetEnrollmentRequest(gomock.Any(), org, name).Return(storedEnrollment, domain.StatusOK())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.GetEnrollmentRequest(w, r, name)
			},
		},
		{
			name:     "When a certificate signing request is created it should contain no UIDs",
			identity: agent,
			body:     `{}`,
			expect: func(d *device.MockService, _ *enrollmentrequest.MockService, c *certificatesigningrequest.MockService) {
				d.EXPECT().GetDevice(gomock.Any(), org, name).Return(storedDevice, domain.StatusOK())
				c.EXPECT().CreateCertificateSigningRequest(gomock.Any(), org, gomock.Any()).
					DoAndReturn(func(_ context.Context, _ uuid.UUID, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
						require.Equal(t, storedDevice.Metadata.Owner, csr.Metadata.Owner)
						require.Equal(t, storedDevice.Metadata.Uid, csr.Metadata.OwnerUid, "the device owns the request")
						return storedCSR, domain.StatusCreated()
					})
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.CreateCertificateSigningRequest(w, r)
			},
		},
		{
			name:     "When a certificate signing request is read it should contain no UIDs",
			identity: agent,
			expect: func(_ *device.MockService, _ *enrollmentrequest.MockService, c *certificatesigningrequest.MockService) {
				c.EXPECT().GetCertificateSigningRequest(gomock.Any(), org, name).Return(storedCSR, domain.StatusOK())
			},
			call: func(h *AgentTransportHandler, w http.ResponseWriter, r *http.Request) {
				h.GetCertificateSigningRequest(w, r, name)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			devices, enrollments, csrs := device.NewMockService(ctrl), enrollmentrequest.NewMockService(ctrl), certificatesigningrequest.NewMockService(ctrl)
			tt.expect(devices, enrollments, csrs)
			caClient := &crypto.CAClient{Cfg: &ca.Config{DeviceManagementRenewalSignerName: "renewal", DeviceSvcClientSignerName: "client"}}
			handler := NewAgentTransportHandler(devices, enrollments, csrs, convert.NewConverter(), caClient, logrus.New())

			ctx := context.WithValue(util.WithOrganizationID(context.Background(), org), consts.IdentityCtxKey, tt.identity)
			w := httptest.NewRecorder()
			tt.call(handler, w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body)).WithContext(ctx))

			require.Less(t, w.Code, http.StatusMultipleChoices, w.Body.String())
			var response map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, name, response["metadata"].(map[string]any)["name"])
			require.Empty(t, uidFields(response))
			require.Equal(t, "uid", lo.FromPtr(storedDevice.Metadata.Uid), "the stored object must not change")
			require.Equal(t, "uid", lo.FromPtr(storedEnrollment.Metadata.Uid), "the stored object must not change")
			require.Equal(t, "uid", lo.FromPtr(storedCSR.Metadata.Uid), "the stored object must not change")
		})
	}
}

func uidFields(value any) []string {
	var found []string
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "uid" || strings.HasSuffix(key, "Uid") {
				found = append(found, key)
			}
			found = append(found, uidFields(child)...)
		}
	case []any:
		for _, child := range value {
			found = append(found, uidFields(child)...)
		}
	}
	return found
}
