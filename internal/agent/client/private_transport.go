package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
)

// privateRequest sends a request on the agent's private transport. Private
// routes are mounted at the server root under /internal and are not part of
// the public generated client surface.
func privateRequest(ctx context.Context, c *agentclient.ClientWithResponses, method, requestPath string, body io.Reader, query url.Values, rcb ...agentclient.RequestEditorFn) (*http.Response, error) {
	httpClient, ok := c.ClientInterface.(*agentclient.Client)
	if !ok {
		return nil, errors.New("private transport requires an agent HTTP client")
	}
	requestURL, err := privateURL(httpClient.Server, requestPath, query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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

func privateURL(server, requestPath string, query url.Values) (string, error) {
	serverURL, err := url.Parse(server)
	if err != nil {
		return "", err
	}
	basePath := strings.TrimSuffix(serverURL.Path, "/")
	basePath = strings.TrimSuffix(basePath, agentclient.ServerUrlApiv1)
	serverURL.Path = basePath + requestPath
	if query != nil {
		serverURL.RawQuery = query.Encode()
	}
	return serverURL.String(), nil
}
