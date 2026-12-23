package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
	"github.com/oapi-codegen/runtime"
)

// The firmware policy client is retained internally while the agent API is
// redesigned. It is deliberately absent from the generated public client.
func (c *Client) GetFirmwarePolicy(ctx context.Context, name string, params *agentapi.GetFirmwarePolicyParams, reqEditors ...RequestEditorFn) (*http.Response, error) {
	req, err := newFirmwarePolicyRequest(c.Server, http.MethodGet, name, nil)
	if err != nil {
		return nil, err
	}
	if params != nil {
		query := req.URL.Query()
		if params.KnownRevision != nil {
			query.Set("knownRevision", fmt.Sprintf("%d", *params.KnownRevision))
		}
		if params.KnownDigest != nil {
			query.Set("knownDigest", *params.KnownDigest)
		}
		req.URL.RawQuery = query.Encode()
	}
	req = req.WithContext(ctx)
	if err := c.applyEditors(ctx, req, reqEditors); err != nil {
		return nil, err
	}
	return c.Client.Do(req)
}

func (c *Client) AcknowledgeFirmwarePolicy(ctx context.Context, name string, body agentapi.AcknowledgeFirmwarePolicyJSONRequestBody, reqEditors ...RequestEditorFn) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := newFirmwarePolicyRequest(c.Server, http.MethodPut, name, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)
	if err := c.applyEditors(ctx, req, reqEditors); err != nil {
		return nil, err
	}
	return c.Client.Do(req)
}

func (c *ClientWithResponses) GetFirmwarePolicy(ctx context.Context, name string, params *agentapi.GetFirmwarePolicyParams, reqEditors ...RequestEditorFn) (*http.Response, error) {
	return c.ClientInterface.(*Client).GetFirmwarePolicy(ctx, name, params, reqEditors...)
}

func (c *ClientWithResponses) AcknowledgeFirmwarePolicy(ctx context.Context, name string, body agentapi.AcknowledgeFirmwarePolicyJSONRequestBody, reqEditors ...RequestEditorFn) (*http.Response, error) {
	return c.ClientInterface.(*Client).AcknowledgeFirmwarePolicy(ctx, name, body, reqEditors...)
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
