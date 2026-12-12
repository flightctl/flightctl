package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	client "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
)

var _ Management = (*management)(nil)

var (
	ErrFirmwareAttemptMissing         = errors.New("outstanding firmware attempt missing from report")
	ErrFirmwareReportSequenceConflict = errors.New("firmware report sequence conflict")
	ErrEmptyResponse                  = errors.New("empty response")
	ErrDeviceNotFound                 = errors.New("device not found - certificate should be wiped and agent restarted")
	ErrFirmwareRenderUnavailable      = errors.New("firmware acquisition render unavailable")
)

// GetAcquisitionRender obtains a fresh authorization for one acquisition call.
// With no report pair it accepts only a full render that has no firmware target.
func (m *management) GetAcquisitionRender(ctx context.Context, name, bootID string, sequence int64) (*v1beta1.Device, firmwaretransport.Binding, error) {
	withReport := bootID != "" && sequence > 0
	if name == "" || (!withReport && (bootID != "" || sequence != 0)) {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	var params *client.GetRenderedDeviceParams
	if withReport {
		params = &client.GetRenderedDeviceParams{FirmwareBootID: &bootID, FirmwareReportSequence: &sequence}
	}
	response, err := m.client.GetRenderedDevice(ctx, name, params, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		return nil
	})
	if err != nil {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	const maxRenderBytes = 16 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxRenderBytes+1))
	if err != nil || len(data) > maxRenderBytes {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	var rendered struct {
		v1beta1.Device
		Transport json.RawMessage `json:"firmwareTransport"`
	}
	if err := json.Unmarshal(data, &rendered); err != nil || rendered.Metadata.Name == nil ||
		*rendered.Metadata.Name != name || rendered.Spec == nil || rendered.Version() == "" {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	if rendered.Spec.Firmware == nil && len(rendered.Transport) == 0 {
		return &rendered.Device, firmwaretransport.Binding{}, nil
	}
	if !withReport || rendered.Spec.Firmware == nil {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	cacheControl := strings.Join(response.Header.Values("Cache-Control"), ",")
	if !slices.ContainsFunc(strings.Split(cacheControl, ","), func(directive string) bool {
		return strings.EqualFold(strings.TrimSpace(directive), "no-store")
	}) {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	binding, err := firmwaretransport.Decode(rendered.Transport)
	if err != nil {
		return nil, firmwaretransport.Binding{}, ErrFirmwareRenderUnavailable
	}
	return &rendered.Device, binding, nil
}

func NewManagement(
	client *client.ClientWithResponses, cb RPCMetricsCallback,
) Management {
	return &management{
		client:                 client,
		rpcMetricsCallbackFunc: cb,
	}
}

type management struct {
	client                 *client.ClientWithResponses
	rpcMetricsCallbackFunc RPCMetricsCallback
}

// SetRPCMetricsCallback sets the callback function to be called when a RPC
// request is made. The callback function is called with the operation name,
// the duration of the request in seconds, and the error if any.
func (m *management) SetRPCMetricsCallback(cb RPCMetricsCallback) {
	m.rpcMetricsCallbackFunc = cb
}

// UpdateDeviceStatus updates the status of the device with the given name.
func (m *management) UpdateDeviceStatus(ctx context.Context, name string, device v1beta1.Device, rcb ...client.RequestEditorFn) error {
	start := time.Now()
	resp, err := m.client.ReplaceDeviceStatusWithResponse(ctx, name, device, rcb...)

	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("update_device_status_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	if resp.JSON400 != nil && resp.JSON400.Reason == v1beta1.StatusReasonFirmwareAttemptMissing {
		return ErrFirmwareAttemptMissing
	}
	if resp.JSON409 != nil && resp.JSON409.Reason == v1beta1.StatusReasonFirmwareReportSequenceConflict {
		return ErrFirmwareReportSequenceConflict
	}
	if resp.StatusCode() != http.StatusOK {
		if resp.JSON400 != nil && resp.JSON400.Message != "" {
			return fmt.Errorf("update device status failed: %s: %s", resp.Status(), resp.JSON400.Message)
		}
		return fmt.Errorf("update device status failed: %s", resp.Status())
	}

	return nil
}

func (m *management) PatchDeviceStatus(ctx context.Context, name string, patch v1beta1.PatchRequest, rcb ...client.RequestEditorFn) error {
	_, err := m.PatchDeviceStatusWithResult(ctx, name, patch, rcb...)
	return err
}

func (m *management) PatchDeviceStatusWithResult(ctx context.Context, name string, patch v1beta1.PatchRequest, rcb ...client.RequestEditorFn) (*v1beta1.Device, error) {
	start := time.Now()
	resp, err := m.client.PatchDeviceStatusWithApplicationJSONPatchPlusJSONBodyWithResponse(ctx, name, patch, rcb...)

	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("patch_device_status_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, err
	}
	if resp.HTTPResponse != nil {
		defer resp.HTTPResponse.Body.Close()
	}

	if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		return nil, fmt.Errorf("patch device status failed: %s", resp.Status())
	}

	return resp.JSON200, nil
}

// GetRenderedDevice returns the rendered device spec for the given device
// and the response code. If the server returns a 200, the rendered device spec
// is returned. A 202 returns a console-only update, while a 204 has no body and
// returns its response code for the caller to evaluate.
func (m *management) GetRenderedDevice(ctx context.Context, name string, params *RenderedDeviceParams, rcb ...client.RequestEditorFn) (*RenderedDevice, int, bool, error) {
	start := time.Now()

	var agentParams *client.GetRenderedDeviceParams
	if params != nil {
		agentParams = &client.GetRenderedDeviceParams{
			KnownRenderedVersion:   params.KnownRenderedVersion,
			FirmwareBootID:         params.FirmwareBootID,
			FirmwareReportSequence: params.FirmwareReportSequence,
		}
	}
	resp, err := m.client.GetRenderedDeviceWithResponse(ctx, name, agentParams, rcb...)

	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("get_rendered_device_spec_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, http.StatusInternalServerError, false, err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	required := false
	switch resp.StatusCode() {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusConflict:
		required = resp.HTTPResponse.Header.Get(agentapi.FirmwarePolicyRequiredHeader) == "true"
	}
	if resp.JSON200 != nil {
		rendered := resp.JSON200
		device := &v1beta1.Device{
			ApiVersion: rendered.ApiVersion,
			Kind:       rendered.Kind,
			Metadata:   rendered.Metadata,
			Spec:       rendered.Spec,
			Status:     rendered.Status,
		}
		result := &RenderedDevice{Device: device}
		if rendered.FirmwareTransport != nil {
			result.FirmwareTransport, err = json.Marshal(rendered.FirmwareTransport)
			if err != nil {
				return nil, resp.StatusCode(), required, fmt.Errorf("encode private firmware transport: %w", err)
			}
		}
		return result, resp.StatusCode(), required, nil
	}
	if resp.JSON202 != nil {
		return &RenderedDevice{Device: resp.JSON202}, resp.StatusCode(), required, nil
	}

	// Check for 404 device not found - only if body contains specific content
	if resp.StatusCode() == http.StatusNotFound {
		// Check the response body for specific device not found content
		// The generated client already reads the body into resp.Body
		if len(resp.Body) > 0 {
			// Check for the exact device not found error pattern from the server
			// Server returns: "Device of name \"<device-name>\" not found"
			if strings.Contains(string(resp.Body), "Device of name") && strings.Contains(string(resp.Body), "not found") {
				return nil, resp.StatusCode(), false, ErrDeviceNotFound
			}
		}
		// 404 but not the specific device not found case - return generic 404
		return nil, resp.StatusCode(), false, nil
	}

	// since there is no JSON204 to return, we have to let the caller evaluate
	// the status code

	return nil, resp.StatusCode(), required, nil
}

// CreateCertificateSigningRequest submits a new CSR to the management server for certificate approval.
// It handles the initial CSR submission and returns the created CSR object with server-assigned metadata.
// The CSR will be processed asynchronously by the server's certificate approval workflow.
func (m *management) CreateCertificateSigningRequest(ctx context.Context, csr v1beta1.CertificateSigningRequest, rcb ...client.RequestEditorFn) (*v1beta1.CertificateSigningRequest, int, error) {
	start := time.Now()
	resp, err := m.client.CreateCertificateSigningRequestWithResponse(ctx, csr, rcb...)

	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("create_certificate_signing_request_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	if resp.JSON400 != nil {
		return nil, resp.StatusCode(), fmt.Errorf("create certificate signing request failed: %s", resp.JSON400.Message)
	}

	if resp.JSON201 != nil {
		return resp.JSON201, resp.StatusCode(), nil
	}

	return nil, resp.StatusCode(), nil
}

// GetCertificateSigningRequest retrieves the current status of a CSR from the management server.
// This method is used to poll for CSR approval status and retrieve the issued certificate when ready.
// The CSR status includes approval/denial state and the signed certificate when approved.
func (m *management) GetCertificateSigningRequest(ctx context.Context, name string, rcb ...client.RequestEditorFn) (*v1beta1.CertificateSigningRequest, int, error) {
	start := time.Now()
	resp, err := m.client.GetCertificateSigningRequestWithResponse(ctx, name, rcb...)

	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("get_certificate_signing_request_duration", time.Since(start).Seconds(), err)
	}

	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if resp.HTTPResponse != nil {
		defer func() { _ = resp.HTTPResponse.Body.Close() }()
	}

	if resp.JSON200 != nil {
		return resp.JSON200, resp.StatusCode(), nil
	}

	return nil, resp.StatusCode(), nil
}
