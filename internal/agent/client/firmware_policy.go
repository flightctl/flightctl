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

	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/oapi-codegen/runtime"
)

func (m *management) GetFirmwarePolicy(ctx context.Context, name string, known firmwarepolicy.Receipt, rcb ...agentclient.RequestEditorFn) (view *firmwarepolicy.View, status int, err error) {
	start := time.Now()
	defer func() {
		if m.rpcMetricsCallbackFunc != nil {
			m.rpcMetricsCallbackFunc("get_firmware_policy_duration", time.Since(start).Seconds(), err)
		}
	}()
	var query url.Values
	if known.Revision != 0 || known.Digest != "" {
		if err := known.Validate(); err != nil {
			return nil, 0, err
		}
		query = make(url.Values)
		query.Set("knownRevision", fmt.Sprintf("%d", known.Revision))
		query.Set("knownDigest", known.Digest)
	}
	response, err := m.firmwarePolicyRequest(ctx, http.MethodGet, name, nil, query, rcb...)
	if err != nil {
		return nil, 0, fmt.Errorf("get firmware policy: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, response.StatusCode, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, firmwarepolicy.MaxWireBytes+1))
	if err != nil {
		return nil, response.StatusCode, err
	}
	parsed, err := firmwarepolicy.ParseView(data)
	if err != nil {
		return nil, response.StatusCode, err
	}
	return &parsed, response.StatusCode, nil
}

func (m *management) AcknowledgeFirmwarePolicy(ctx context.Context, name string, receipt firmwarepolicy.Receipt, rcb ...agentclient.RequestEditorFn) (status int, err error) {
	start := time.Now()
	defer func() {
		if m.rpcMetricsCallbackFunc != nil {
			m.rpcMetricsCallbackFunc("acknowledge_firmware_policy_duration", time.Since(start).Seconds(), err)
		}
	}()
	if err := receipt.Validate(); err != nil {
		return 0, err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return 0, err
	}
	response, err := m.firmwarePolicyRequest(ctx, http.MethodPut, name, bytes.NewReader(data), nil, rcb...)
	if err != nil {
		return 0, fmt.Errorf("acknowledge firmware policy: %w", err)
	}
	if response == nil {
		return 0, errors.New("empty policy acknowledgement response")
	}
	defer func() { _ = response.Body.Close() }()
	return response.StatusCode, nil
}

func (m *management) firmwarePolicyRequest(ctx context.Context, method, name string, body io.Reader, query url.Values, rcb ...agentclient.RequestEditorFn) (*http.Response, error) {
	httpClient, ok := m.client.ClientInterface.(*agentclient.Client)
	if !ok {
		return nil, errors.New("firmware policy transport requires an agent HTTP client")
	}
	req, err := newFirmwarePolicyRequest(httpClient.Server, method, name, body)
	if err != nil {
		return nil, err
	}
	if query != nil {
		req.URL.RawQuery = query.Encode()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(ctx)
	for _, editor := range httpClient.RequestEditors {
		if err := editor(ctx, req); err != nil {
			return nil, err
		}
	}
	for _, editor := range rcb {
		if err := editor(ctx, req); err != nil {
			return nil, err
		}
	}
	return httpClient.Client.Do(req)
}

func newFirmwarePolicyRequest(server, method, name string, body io.Reader) (*http.Request, error) {
	pathName, err := runtime.StyleParamWithOptions("simple", false, "name", name, runtime.StyleParamOptions{ParamLocation: runtime.ParamLocationPath, Type: "string"})
	if err != nil {
		return nil, err
	}
	serverURL, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	operationPath := fmt.Sprintf("/devices/%s/firmwarepolicy", pathName)
	if strings.HasPrefix(operationPath, "/") {
		operationPath = "." + operationPath
	}
	requestURL, err := serverURL.Parse(operationPath)
	if err != nil {
		return nil, err
	}
	return http.NewRequest(method, requestURL.String(), body)
}
