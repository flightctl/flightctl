package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/client"
	"github.com/stretchr/testify/require"
)

// recordingHTTPClient captures the requests issued by the generated API client
// so tests can assert on the method, path and query string that a CLI command
// dispatches, and replies with a canned response.
type recordingHTTPClient struct {
	requests []*http.Request
	bodies   []string
	// response supplies the reply for every call.
	response func() *http.Response
	// responseFor, when set, supplies a reply based on the request.
	responseFor func(*http.Request) *http.Response
}

func (r *recordingHTTPClient) Do(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = string(raw)
	}
	r.requests = append(r.requests, req)
	r.bodies = append(r.bodies, body)

	if r.responseFor != nil {
		return r.responseFor(req), nil
	}
	return r.response(), nil
}

func jsonResponse(t *testing.T, statusCode int, payload interface{}) *http.Response {
	t.Helper()

	raw, err := json.Marshal(payload)
	require.NoError(t, err)

	return &http.Response{
		StatusCode: statusCode,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func newRecordingClient(t *testing.T, statusCode int, payload interface{}) (*client.Client, *recordingHTTPClient) {
	t.Helper()

	return newRecordingClientFunc(t, func(*http.Request) *http.Response {
		return jsonResponse(t, statusCode, payload)
	})
}

// newRecordingClientFunc builds a client whose response depends on the request,
// for commands that issue more than one API call.
func newRecordingClientFunc(t *testing.T, responseFor func(*http.Request) *http.Response) (*client.Client, *recordingHTTPClient) {
	t.Helper()

	rec := &recordingHTTPClient{responseFor: responseFor}
	apiClient, err := apiclient.NewClientWithResponses("http://example.com", apiclient.WithHTTPClient(rec))
	require.NoError(t, err)

	return client.NewTestClient(apiClient), rec
}

// newSequencedRecordingClient replies with one canned response per call, so a
// test can drive an apply that falls back from a create to a replace.
func newSequencedRecordingClient(t *testing.T, responses ...func() *http.Response) (*client.Client, *recordingHTTPClient) {
	t.Helper()

	call := 0
	rec := &recordingHTTPClient{}
	rec.response = func() *http.Response {
		require.Less(t, call, len(responses), "the client issued more requests than the test expected")
		next := responses[call]
		call++
		return next()
	}
	apiClient, err := apiclient.NewClientWithResponses("http://example.com", apiclient.WithHTTPClient(rec))
	require.NoError(t, err)

	return client.NewTestClient(apiClient), rec
}

// writeMinimalClientConfig writes an empty client config so that
// GlobalOptions.Validate does not fail on a missing login.
func writeMinimalClientConfig(t *testing.T) string {
	t.Helper()

	configFile := filepath.Join(t.TempDir(), "client.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("{}"), 0600))
	return configFile
}
