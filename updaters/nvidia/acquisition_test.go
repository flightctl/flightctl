package nvidia

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeHandlerBody writes canned handler output. These tests assert the client
// side, so a handler write error is not meaningful.
func writeHandlerBody(w http.ResponseWriter, value string) {
	_, _ = fmt.Fprint(w, value)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAcquisitionDownloadTreatsMissingObjectAsRetryable(t *testing.T) {
	base, err := url.Parse("https://repository.test/repo")
	require.NoError(t, err)
	client := &repositoryClient{base: base, client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})}}
	_, err = client.download(t.Context(), "artifact")
	require.ErrorContains(t, err, "ArtifactUnavailable")
}

func TestAcquireSelectedArtifactsResumesAfterSidecarFailure(t *testing.T) {
	const payload, sidecar = "capsule", "signature"
	var payloadCalls, sidecarCalls atomic.Int32
	var rotated atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token := "Bearer initial-canary"
		if rotated.Load() {
			token = "Bearer rotated-canary"
		}
		if req.Header.Get("Authorization") != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch req.URL.Path {
		case "/repo/capsule":
			payloadCalls.Add(1)
			writeHandlerBody(w, payload)
		case "/repo/sidecar":
			if sidecarCalls.Add(1) == 1 {
				w.Header().Set("Content-Length", "9")
				writeHandlerBody(w, "sig")
				return
			}
			writeHandlerBody(w, sidecar)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	input := firmwaretransport.AcquisitionInput{
		Binding: firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{
			{Repository: "repo", URL: server.URL + "/repo", CACrt: base64.StdEncoding.EncodeToString(ca),
				Auth: &firmwaretransport.Auth{Modes: []string{"bearer"}, Token: "initial-canary"}},
		}},
		Dial: map[string][]netip.Addr{"repo": {netip.MustParseAddr("127.0.0.1")}}, WorkspaceBytes: 4096,
	}
	selected := SelectionCheckpoint{Selection: Selection{Artifacts: []SelectedArtifact{{
		Kind: "overlay", Name: "boot",
		Artifact:  &Artifact{Source: Source{Type: "http", Repository: "repo", Suffix: "capsule"}, Digest: firmwarepolicy.Hash([]byte(payload))},
		Signature: &Artifact{Source: Source{Type: "http", Repository: "repo", Suffix: "sidecar"}, Digest: firmwarepolicy.Hash([]byte(sidecar))},
	}}}}
	workspace := t.TempDir()
	// Fixture network access is explicit. The native dispatch path validates all
	// destinations before handing them to the updater.
	_, err := AcquireSelectedArtifacts(context.Background(), input, selected, workspace)
	require.ErrorAs(t, err, new(*SelectionError))
	require.ErrorContains(t, err, "ArtifactUnavailable")
	files, err := os.ReadDir(workspace)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, cacheObjectName(selected.Artifacts[0].Artifact.Digest), files[0].Name())

	rotated.Store(true)
	input.Binding.Sources[0].Auth.Token = "rotated-canary"
	result, err := AcquireSelectedArtifacts(context.Background(), input, selected, workspace)
	require.NoError(t, err)
	require.Len(t, result.Objects, 2)
	require.EqualValues(t, 1, payloadCalls.Load())
	require.EqualValues(t, 2, sidecarCalls.Load())

	capsule := filepath.Join(workspace, cacheObjectName(selected.Artifacts[0].Artifact.Digest))
	require.NoError(t, os.WriteFile(capsule, []byte("corrupt"), 0o600))
	_, err = AcquireSelectedArtifacts(context.Background(), input, selected, workspace)
	require.NoError(t, err)
	require.EqualValues(t, 2, payloadCalls.Load())
}

func TestAcquisitionRedirectKeepsCredentialsWithinRepository(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location func(string) string
		allowed  bool
	}{
		{name: "When a redirect stays within the Repository it should forward credentials",
			location: func(_ string) string { return "/repo/target" }, allowed: true},
		{name: "When a different hostname shares IP and port it should reject",
			location: func(base string) string { return strings.Replace(base, "127.0.0.1", "localhost", 1) + "/repo/target" }},
		{name: "When a redirect escapes the base path it should reject",
			location: func(_ string) string { return "/other/target" }},
		{name: "When a redirect contains a dot segment it should reject",
			location: func(_ string) string { return "/repo/path/../target" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAcquisitionRedirect(t, tc.location, tc.allowed)
		})
	}
}

func testAcquisitionRedirect(t *testing.T, location func(string) string, allowed bool) {
	var redirected atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "Bearer redirect-canary", req.Header.Get("Authorization"))
		assert.NotEmpty(t, req.TLS.PeerCertificates)
		if req.URL.Path == "/repo/start" {
			w.Header().Set("Location", location("https://"+req.Host))
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		redirected.Add(1)
		writeHandlerBody(w, "data")
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
	server.StartTLS()
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	key, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	source := firmwaretransport.Source{URL: server.URL + "/repo", CACrt: base64.StdEncoding.EncodeToString(cert),
		Auth: &firmwaretransport.Auth{
			Token: "redirect-canary", TLSCrt: base64.StdEncoding.EncodeToString(cert), TLSKey: base64.StdEncoding.EncodeToString(keyPEM),
		}}
	client, err := newRepositoryClient(source, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil)
	require.NoError(t, err)
	defer client.client.CloseIdleConnections()
	response, err := client.download(t.Context(), "start")
	if !allowed {
		require.ErrorContains(t, err, "SourceRejected")
		require.NotContains(t, err.Error(), "redirect-canary")
		require.Zero(t, redirected.Load())
		return
	}
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.EqualValues(t, 1, redirected.Load())
}
