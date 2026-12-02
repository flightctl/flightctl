package main

import (
	"bytes"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestRegistryReferrersUsesExplicitCertDir(t *testing.T) {
	const index = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	subject := digest.FromString("os image")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/systems/os/referrers/"+subject.String() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
		w.Header().Set("Docker-Content-Digest", digest.FromString(index).String())
		_, _ = w.Write([]byte(index))
	}))
	t.Cleanup(server.Close)
	certDir := t.TempDir()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	require.NoError(t, os.WriteFile(filepath.Join(certDir, "ca.crt"), cert, 0o600))
	args := []string{"--image", strings.TrimPrefix(server.URL, "https://") + "/systems/os@" + subject.String(), "--no-creds", "--timeout=5s"}
	for _, tc := range []struct {
		name string
		dir  string
		ok   bool
	}{
		{name: "When the endpoint CA is selected it should trust the registry", dir: certDir, ok: true},
		{name: "When the CA is absent it should retain TLS verification", dir: t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			err := runRegistryReferrers(append(args, "--cert-dir", tc.dir), &output)
			if tc.ok {
				require.NoError(t, err)
				require.JSONEq(t, index, output.String())
			} else {
				require.ErrorContains(t, err, "certificate signed by unknown authority")
				require.Empty(t, output.String())
			}
		})
	}
}
