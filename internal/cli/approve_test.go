package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/stretchr/testify/require"
)

func TestParseAndValidateKindNameFromArgsApprove(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		expectedKind  ResourceKind
		expectedName  string
		expectError   bool
		errorContains string
	}{
		// EnrollmentRequest tests - slash format
		{
			name:         "enrollment_request_slash_format",
			args:         []string{"enrollmentrequest/test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "er_short_slash_format",
			args:         []string{"er/test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "plural_enrollmentrequest_slash_format",
			args:         []string{"enrollmentrequests/test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},

		// EnrollmentRequest tests - space format (new functionality)
		{
			name:         "enrollment_request_space_format",
			args:         []string{"enrollmentrequest", "test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "er_short_space_format",
			args:         []string{"er", "test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "plural_enrollmentrequest_space_format",
			args:         []string{"enrollmentrequests", "test1"},
			expectedKind: EnrollmentRequestKind,
			expectedName: "test1",
			expectError:  false,
		},

		// CertificateSigningRequest tests - slash format
		{
			name:         "csr_slash_format",
			args:         []string{"certificatesigningrequest/test1"},
			expectedKind: CertificateSigningRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "csr_short_slash_format",
			args:         []string{"csr/test1"},
			expectedKind: CertificateSigningRequestKind,
			expectedName: "test1",
			expectError:  false,
		},

		// CertificateSigningRequest tests - space format (new functionality)
		{
			name:         "csr_space_format",
			args:         []string{"certificatesigningrequest", "test1"},
			expectedKind: CertificateSigningRequestKind,
			expectedName: "test1",
			expectError:  false,
		},
		{
			name:         "csr_short_space_format",
			args:         []string{"csr", "test1"},
			expectedKind: CertificateSigningRequestKind,
			expectedName: "test1",
			expectError:  false,
		},

		// Error cases
		{
			name:          "no_arguments",
			args:          []string{},
			expectError:   true,
			errorContains: "no arguments provided",
		},
		{
			name:          "slash_format_empty_name",
			args:          []string{"er/"},
			expectError:   true,
			errorContains: "resource name cannot be empty when using TYPE/NAME format",
		},
		{
			name:          "slash_format_with_extra_args",
			args:          []string{"er/test1", "extra"},
			expectError:   true,
			errorContains: "cannot mix TYPE/NAME syntax with additional arguments",
		},
		{
			name:          "space_format_too_many_args",
			args:          []string{"er", "test1", "test2"},
			expectError:   true,
			errorContains: "exactly one resource name must be specified",
		},
		{
			name:          "space_format_no_name",
			args:          []string{"er"},
			expectError:   true,
			errorContains: "exactly one resource name must be specified",
		},
		{
			name:          "invalid_resource_type",
			args:          []string{"invalidtype", "test1"},
			expectError:   true,
			errorContains: "invalid resource kind: invalidtype",
		},
		{
			name:          "invalid_resource_type_slash",
			args:          []string{"invalidtype/test1"},
			expectError:   true,
			errorContains: "invalid resource kind: invalidtype",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			kind, name, err := parseAndValidateKindNameFromArgsSingle(tc.args)
			if tc.expectError {
				require.Error(err, "expected an error but got none")
				if tc.errorContains != "" {
					require.Contains(err.Error(), tc.errorContains,
						"expected error to contain %q", tc.errorContains)
				}
				return
			}

			require.NoError(err, "unexpected error")
			require.Equal(tc.expectedKind, kind, "unexpected kind")
			require.Equal(tc.expectedName, name, "unexpected name")
		})
	}
}

func TestCmdApproveEnrollmentRequest(t *testing.T) {
	tests := []struct {
		name        string
		rejected    bool
		wantVersion string
		getStatus   int
		getResponse string
		wantError   string
	}{
		{
			name:     "When a pending request is approved it should not send a resource version",
			rejected: false,
		},
		{
			name:        "When a rejected request is approved it should override with the observed resource version",
			rejected:    true,
			wantVersion: "7",
		},
		{
			name:        "When the request cannot be read it should report the API error",
			getStatus:   http.StatusNotFound,
			getResponse: `{"code":404,"message":"enrollment request not found"}`,
			wantError:   "enrollment request not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type requestRecord struct {
				method string
				path   string
				body   api.EnrollmentRequestApproval
			}
			approvals := make(chan requestRecord, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet:
					if tt.getStatus != 0 {
						w.WriteHeader(tt.getStatus)
						_, _ = io.WriteString(w, tt.getResponse)
						return
					}
					status := `{}`
					if tt.rejected {
						status = `{"conditions":[],"rejection":{"rejectedAt":"2026-01-01T00:00:00Z","rejectedBy":"admin","reason":"Manually rejected"}}`
					}
					_, _ = fmt.Fprintf(w, `{"kind":"EnrollmentRequest","metadata":{"name":"er-a","resourceVersion":"7"},"spec":{},"status":%s}`, status)
				case r.Method == http.MethodPut:
					record := requestRecord{method: r.Method, path: r.URL.Path}
					if err := json.NewDecoder(r.Body).Decode(&record.body); err != nil {
						t.Errorf("decoding approval request: %v", err)
					}
					approvals <- record
					_, _ = io.WriteString(w, `{"kind":"EnrollmentRequest","metadata":{"name":"er-a"}}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer server.Close()
			configDir := t.TempDir()
			config := fmt.Appendf(nil, "service:\n  server: %s\n", server.URL)
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "client.yaml"), config, 0600))

			cmd := NewCmdApprove()
			cmd.SilenceErrors = true
			cmd.SetArgs([]string{"--config-dir", configDir, "enrollmentrequest/er-a"})
			err := cmd.ExecuteContext(t.Context())
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			record := <-approvals
			require.Equal(t, "/api/v1/enrollmentrequests/er-a/approval", record.path)
			require.True(t, record.body.Approved)
			if tt.wantVersion == "" {
				require.Nil(t, record.body.ResourceVersion)
			} else {
				require.NotNil(t, record.body.ResourceVersion)
				require.Equal(t, tt.wantVersion, *record.body.ResourceVersion)
			}
		})
	}
}
