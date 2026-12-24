package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	client "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
)

var _ Management = (*management)(nil)
var _ FirmwareManagement = (*management)(nil)

var (
	ErrFirmwareAttemptMissing           = errors.New("outstanding firmware attempt missing from report")
	ErrEnrollmentHookTransitionConflict = errors.New("enrollment hook transition conflict")
	ErrStaleStatusVersion               = errors.New("stale status version")
	ErrStatusWriteBadRequest            = errors.New("update device status failed")
	ErrEmptyResponse                    = errors.New("empty response")
	ErrDeviceNotFound                   = errors.New("device not found - certificate should be wiped and agent restarted")
)

// StatusWriteError is a rejected status write that carries the server state
// needed to recover without reading the device status again.
type StatusWriteError struct {
	Err     error
	Details *domain.StatusDetails
}

func (e *StatusWriteError) Error() string { return e.Err.Error() }

func (e *StatusWriteError) Unwrap() error { return e.Err }

func statusWriteError(err error, status *domain.Status) error {
	if status == nil || status.Details == nil {
		return err
	}
	return &StatusWriteError{Err: err, Details: status.Details}
}

func statusFromPublic(status *v1beta1.Status) *domain.Status {
	if status == nil {
		return nil
	}
	return &domain.Status{
		ApiVersion: status.ApiVersion,
		Kind:       status.Kind,
		Code:       status.Code,
		Message:    status.Message,
		Reason:     status.Reason,
		Status:     status.Status,
		Details:    statusDetailsToDomain(status.Details),
	}
}

func statusDetailsToDomain(in *v1beta1.StatusDetails) *domain.StatusDetails {
	if in == nil {
		return nil
	}
	return &domain.StatusDetails{
		AgentStatusVersion:       in.AgentStatusVersion,
		EnrollmentHooksCondition: in.EnrollmentHooksCondition,
	}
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

	if resp.JSON400 != nil && resp.JSON400.Reason == domain.StatusReasonFirmwareAttemptMissing {
		return statusWriteError(ErrFirmwareAttemptMissing, statusFromPublic(resp.JSON400))
	}
	if resp.JSON409 != nil && resp.JSON409.Reason == v1beta1.StatusReasonStaleStatusVersion {
		return statusWriteError(ErrStaleStatusVersion, statusFromPublic(resp.JSON409))
	}
	if resp.JSON409 != nil && resp.JSON409.Reason == v1beta1.StatusReasonEnrollmentHookTransitionConflict {
		return statusWriteError(ErrEnrollmentHookTransitionConflict, statusFromPublic(resp.JSON409))
	}
	if resp.StatusCode() == http.StatusBadRequest {
		if resp.JSON400 != nil && resp.JSON400.Message != "" {
			return fmt.Errorf("%w: %s: %s", ErrStatusWriteBadRequest, resp.Status(), resp.JSON400.Message)
		}
		return fmt.Errorf("%w: %s", ErrStatusWriteBadRequest, resp.Status())
	}
	if resp.StatusCode() != http.StatusOK {
		return fmt.Errorf("update device status failed: %s", resp.Status())
	}
	return nil
}

// UpdateDeviceStatusPrivate sends the private status graph, including firmware.
func (m *management) UpdateDeviceStatusPrivate(ctx context.Context, name string, device domain.Device, rcb ...client.RequestEditorFn) error {
	start := time.Now()
	body, err := json.Marshal(device)
	if err != nil {
		return err
	}
	resp, err := privateRequest(ctx, m.client, http.MethodPut, fmt.Sprintf("/internal/devices/%s/status", url.PathEscape(name)), bytes.NewReader(body), nil, rcb...)
	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("update_device_status_duration", time.Since(start).Seconds(), err)
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusBadRequest:
		status := privateResponseStatus(respBody)
		if status != nil && status.Reason == domain.StatusReasonFirmwareAttemptMissing {
			return statusWriteError(ErrFirmwareAttemptMissing, status)
		}
		if status != nil && status.Message != "" {
			return fmt.Errorf("%w: %s: %s", ErrStatusWriteBadRequest, resp.Status, status.Message)
		}
		return fmt.Errorf("%w: %s", ErrStatusWriteBadRequest, resp.Status)
	case http.StatusConflict:
		status := privateResponseStatus(respBody)
		if status != nil {
			switch status.Reason {
			case domain.StatusReasonStaleStatusVersion:
				return statusWriteError(ErrStaleStatusVersion, status)
			case domain.StatusReasonEnrollmentHookTransitionConflict:
				return statusWriteError(ErrEnrollmentHookTransitionConflict, status)
			}
		}
	}
	return fmt.Errorf("update device status failed: %s", resp.Status)
}

func privateResponseStatus(body []byte) *domain.Status {
	var status domain.Status
	if err := json.Unmarshal(body, &status); err != nil {
		return nil
	}
	return &status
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
func (m *management) GetRenderedDevice(ctx context.Context, name string, params *v1beta1.GetRenderedDeviceParams, rcb ...client.RequestEditorFn) (*v1beta1.Device, int, bool, error) {
	start := time.Now()

	resp, err := m.client.GetRenderedDeviceWithResponse(ctx, name, params, rcb...)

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
		required = resp.HTTPResponse.Header.Get(firmwarepolicy.PolicyRequiredHeader) == "true"
	}
	if resp.JSON200 != nil {
		return resp.JSON200, resp.StatusCode(), required, nil
	}
	if resp.JSON202 != nil {
		return resp.JSON202, resp.StatusCode(), required, nil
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

// GetRenderedDevicePrivate retrieves the private rendered device directly
// from the response body so firmware fields survive even after the public
// generated model no longer contains them.
func (m *management) GetRenderedDevicePrivate(ctx context.Context, name string, params *v1beta1.GetRenderedDeviceParams, rcb ...client.RequestEditorFn) (*domain.Device, int, bool, error) {
	start := time.Now()
	var query url.Values
	if params != nil && params.KnownRenderedVersion != nil {
		query = url.Values{}
		query.Set("knownRenderedVersion", *params.KnownRenderedVersion)
	}
	resp, err := privateRequest(ctx, m.client, http.MethodGet, fmt.Sprintf("/internal/devices/%s/rendered", url.PathEscape(name)), nil, query, rcb...)
	if m.rpcMetricsCallbackFunc != nil {
		m.rpcMetricsCallbackFunc("get_rendered_device_spec_duration", time.Since(start).Seconds(), err)
	}
	if err != nil {
		return nil, http.StatusInternalServerError, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, false, err
	}

	required := false
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusConflict:
		required = resp.Header.Get(firmwarepolicy.PolicyRequiredHeader) == "true"
	}

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		var device domain.Device
		if err := json.Unmarshal(respBody, &device); err != nil {
			return nil, resp.StatusCode, required, err
		}
		return &device, resp.StatusCode, required, nil
	case http.StatusNotFound:
		if len(respBody) > 0 && strings.Contains(string(respBody), "Device of name") && strings.Contains(string(respBody), "not found") {
			return nil, resp.StatusCode, false, ErrDeviceNotFound
		}
		return nil, resp.StatusCode, required, nil
	default:
		return nil, resp.StatusCode, required, nil
	}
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
