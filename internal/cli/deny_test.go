package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/stretchr/testify/require"
)

func TestDenyValidate(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		reason        string
		expectError   bool
		errorContains string
	}{
		{
			name: "When an enrollment request is supplied it should accept the kind",
			args: []string{"enrollmentrequest/er-a"},
		},
		{
			name: "When a short enrollment request kind is supplied it should accept the kind",
			args: []string{"er/er-a"},
		},
		{
			name: "When a certificate signing request is supplied it should accept the kind",
			args: []string{"csr/csr-a"},
		},
		{
			name:          "When an unsupported kind is supplied it should reject the kind",
			args:          []string{"device/device-a"},
			expectError:   true,
			errorContains: "kind must be either enrollmentrequest or certificatesigningrequest",
		},
		{
			name:   "When a reason is supplied for an enrollment request it should accept it",
			args:   []string{"enrollmentrequest/er-a"},
			reason: "  Suspected cloned identity  ",
		},
		{
			name:          "When a reason is supplied for a certificate signing request it should reject it",
			args:          []string{"csr/csr-a"},
			reason:        "reason",
			expectError:   true,
			errorContains: "reason only applies to rejecting an enrollmentrequest",
		},
		{
			name:          "When the reason is too long it should reject it",
			args:          []string{"enrollmentrequest/er-a"},
			reason:        strings.Repeat("a", 1025),
			expectError:   true,
			errorContains: "reason must be at most 1024 characters",
		},
	}
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "client.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("service:\n  server: https://example.invalid\n"), 0600))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := DefaultDenyOptions()
			options.ConfigFilePath = configPath
			options.Reason = tc.reason
			err := options.Validate(tc.args)
			if tc.expectError {
				require.ErrorContains(t, err, tc.errorContains)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCmdDenyEnrollmentRequest(t *testing.T) {
	const rejectedStatus = `{"conditions":[],"rejection":{"rejectedAt":"2026-01-01T00:00:00Z","rejectedBy":"admin","reason":"Manually rejected"}}`
	tests := []struct {
		name        string
		statusCode  int
		response    string
		getStatus   int
		getResponse string
		reason      string
		wantReason  string
		wantError   string
	}{
		{
			name:       "When a pending enrollment request is denied it should commit the rejection",
			statusCode: http.StatusOK,
			response:   `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"}}`,
		},
		{
			name:       "When a reason is supplied it should send it with the rejection",
			statusCode: http.StatusOK,
			response:   `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"}}`,
			reason:     "  Suspected cloned identity  ",
			wantReason: "Suspected cloned identity",
		},
		{
			name:       "When the enrollment request is already approved it should report the API conflict",
			statusCode: http.StatusConflict,
			response:   `{"code":409,"message":"Enrollment request is already approved"}`,
			wantError:  "Enrollment request is already approved",
		},
		{
			name:        "When the server does not record the rejection it should report an error",
			statusCode:  http.StatusOK,
			response:    `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"}}`,
			getStatus:   http.StatusOK,
			getResponse: `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"},"status":{"conditions":[]}}`,
			wantError:   "server did not record the rejection",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type requestRecord struct {
				method string
				path   string
				body   api.EnrollmentRequestApproval
			}
			requests := make(chan requestRecord, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record := requestRecord{method: r.Method, path: r.URL.Path}
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					requests <- record
					status := tt.getStatus
					if status == 0 {
						status = http.StatusOK
					}
					body := tt.getResponse
					if body == "" {
						body = `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"},"status":` + rejectedStatus + `}`
					}
					w.WriteHeader(status)
					if _, err := io.WriteString(w, body); err != nil {
						t.Errorf("writing enrollment request response: %v", err)
					}
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&record.body); err != nil {
					t.Errorf("decoding denial request: %v", err)
				}
				requests <- record
				w.WriteHeader(tt.statusCode)
				if _, err := io.WriteString(w, tt.response); err != nil {
					t.Errorf("writing denial response: %v", err)
				}
			}))
			defer server.Close()
			configDir := t.TempDir()
			config := fmt.Appendf(nil, "service:\n  server: %s\n", server.URL)
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "client.yaml"), config, 0600))

			cmd := NewCmdDeny()
			cmd.SilenceErrors = true
			args := []string{"--config-dir", configDir, "enrollmentrequest/er-a"}
			if tt.reason != "" {
				args = append(args, "--reason", tt.reason)
			}
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(t.Context())
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			record := <-requests
			require.Equal(t, http.MethodPut, record.method)
			require.Equal(t, "/api/v1/enrollmentrequests/er-a/approval", record.path)
			require.False(t, record.body.Approved)
			require.Nil(t, record.body.Labels)
			require.Nil(t, record.body.ReplaceLabels)
			if tt.wantReason == "" {
				require.Nil(t, record.body.Reason)
			} else {
				require.NotNil(t, record.body.Reason)
				require.Equal(t, tt.wantReason, *record.body.Reason)
			}
			verify := <-requests
			require.Equal(t, http.MethodGet, verify.method)
			require.Equal(t, "/api/v1/enrollmentrequests/er-a", verify.path)
		})
	}
}
