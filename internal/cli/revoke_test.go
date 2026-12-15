package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestRevokeValidate(t *testing.T) {
	configFile := writeMinimalClientConfig(t)

	tests := []struct {
		name        string
		args        []string
		reason      string
		wantErr     bool
		errContains string
	}{
		{
			name:   "When the CSR shorthand is supplied it should be accepted",
			args:   []string{"csr/credential-a"},
			reason: "credential compromised",
		},
		{
			name:   "When the singular kind and name are supplied it should be accepted",
			args:   []string{"certificatesigningrequest", "credential-a"},
			reason: "credential compromised",
		},
		{
			name:   "When the plural kind is supplied it should be accepted",
			args:   []string{"certificatesigningrequests/credential-a"},
			reason: "credential compromised",
		},
		{
			name:        "When a resource kind other than a CSR is supplied it should be rejected",
			args:        []string{"device/device-a"},
			reason:      "credential compromised",
			wantErr:     true,
			errContains: "kind must be certificatesigningrequest",
		},
		{
			name:        "When no CSR name is supplied it should be rejected",
			args:        []string{"csr"},
			reason:      "credential compromised",
			wantErr:     true,
			errContains: "exactly one resource name must be specified",
		},
		{
			name:        "When the CSR name contains selector syntax it should be rejected",
			args:        []string{"csr/credential,a"},
			reason:      "credential compromised",
			wantErr:     true,
			errContains: "invalid certificate signing request name",
		},
		{
			name:        "When no reason is supplied it should be rejected",
			args:        []string{"csr/credential-a"},
			wantErr:     true,
			errContains: "--reason is required",
		},
		{
			name:        "When the reason is blank it should be rejected",
			args:        []string{"csr/credential-a"},
			reason:      "   ",
			wantErr:     true,
			errContains: "--reason is required",
		},
		{
			name:   "When the reason is exactly 1024 characters it should be accepted",
			args:   []string{"csr/credential-a"},
			reason: strings.Repeat("x", 1024),
		},
		{
			name:        "When the reason exceeds 1024 characters it should be rejected",
			args:        []string{"csr/credential-a"},
			reason:      strings.Repeat("x", 1025),
			wantErr:     true,
			errContains: "at most 1024 characters",
		},
		{
			name:   "When the reason contains 1024 multibyte characters it should be accepted",
			args:   []string{"csr/credential-a"},
			reason: strings.Repeat("é", 1024),
		},
		{
			name:        "When the reason exceeds 1024 multibyte characters it should be rejected",
			args:        []string{"csr/credential-a"},
			reason:      strings.Repeat("é", 1025),
			wantErr:     true,
			errContains: "at most 1024 characters",
		},
		{
			name:        "When extra resource names are supplied it should be rejected",
			args:        []string{"csr", "credential-a", "credential-b"},
			reason:      "credential compromised",
			wantErr:     true,
			errContains: "exactly one resource name must be specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := DefaultRevokeOptions()
			o.ConfigFilePath = configFile
			o.Reason = tt.reason

			err := o.Validate(tt.args)
			if tt.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errContains)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRevokeDispatchesRevocationRequest(t *testing.T) {
	response := api.CertificateSigningRequest{
		ApiVersion: api.CertificateSigningRequestAPIVersion,
		Kind:       api.CertificateSigningRequestKind,
	}
	c, rec := newRecordingClient(t, http.StatusOK, response)

	o := DefaultRevokeOptions()
	o.Reason = "credential compromised"

	var output bytes.Buffer
	require.NoError(t, o.revoke(context.Background(), c.ClientWithResponses, "credential-a", &output))
	require.Contains(t, output.String(), "credential-a")

	require.Len(t, rec.requests, 1)
	require.Equal(t, http.MethodPost, rec.requests[0].Method)
	require.Equal(t, "/certificatesigningrequests/credential-a/revocation", rec.requests[0].URL.Path)

	var body api.EnrollmentCertificateRevocationRequest
	require.NoError(t, json.Unmarshal([]byte(rec.bodies[0]), &body))
	require.Equal(t, "credential compromised", body.Reason)
}

func TestRevokeReportsAPIError(t *testing.T) {
	c, _ := newRecordingClient(t, http.StatusConflict, api.Status{
		Code:    http.StatusConflict,
		Message: "only issued enrollment credentials may be revoked",
	})

	o := DefaultRevokeOptions()
	o.Reason = "credential compromised"

	err := o.revoke(context.Background(), c.ClientWithResponses, "credential-a", io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "revoking certificate signing request credential-a: failed")
	require.Contains(t, err.Error(), "only issued enrollment credentials may be revoked")
}

func TestCmdRevokeRequiresReason(t *testing.T) {
	cmd := NewCmdRevoke()
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"csr/credential-a"})

	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), `required flag(s) "reason" not set`)
}

func TestCmdRevokeConfirmationFlag(t *testing.T) {
	cmd := NewCmdRevoke()

	flag := cmd.Flags().Lookup("yes")
	require.NotNil(t, flag)
	require.Equal(t, "y", flag.Shorthand)
}

func TestRevokeConfirmPrompt(t *testing.T) {
	tests := []struct {
		name       string
		devices    int64
		countKnown bool
		expected   string
	}{
		{
			name:       "When no devices use the credential it should say so",
			countKnown: true,
			devices:    0,
			expected:   `Enrollment credential "credential-a" is not currently associated with any devices. Are you sure you want to continue?`,
		},
		{
			name:       "When one device uses the credential it should use the singular",
			countKnown: true,
			devices:    1,
			expected:   `Enrollment credential "credential-a" is currently associated with 1 device. Are you sure you want to continue?`,
		},
		{
			name:       "When multiple devices use the credential it should report the count",
			countKnown: true,
			devices:    178,
			expected:   `Enrollment credential "credential-a" is currently associated with 178 devices. Are you sure you want to continue?`,
		},
		{
			name:       "When the count is unknown it should say so",
			countKnown: false,
			expected:   `Enrollment credential "credential-a" is currently associated with an unknown number of devices. Are you sure you want to continue?`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, revokeConfirmPrompt("credential-a", tt.devices, tt.countKnown))
		})
	}
}

func TestCountDevicesUsingEnrollmentCredential(t *testing.T) {
	tests := []struct {
		name          string
		items         int
		remaining     *int64
		wantCount     int64
		wantRequests  int
		wantRemaining bool
	}{
		{
			name:          "When the server reports remaining devices it should add them to the returned item",
			items:         1,
			remaining:     lo.ToPtr(int64(177)),
			wantCount:     178,
			wantRequests:  1,
			wantRemaining: true,
		},
		{
			name:          "When exactly two devices use the credential it should count both",
			items:         1,
			remaining:     lo.ToPtr(int64(1)),
			wantCount:     2,
			wantRequests:  1,
			wantRemaining: true,
		},
		{
			name:         "When only one device uses the credential it should return one",
			items:        1,
			wantCount:    1,
			wantRequests: 1,
		},
		{
			name:         "When no devices use the credential it should return zero",
			items:        0,
			wantCount:    0,
			wantRequests: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, "/devices", req.URL.Path)
				require.Equal(t, "enrollmentCertificateName=credential-a", req.URL.Query().Get("fieldSelector"))
				require.Equal(t, "1", req.URL.Query().Get("limit"))
				require.Empty(t, req.URL.Query().Get("continue"))

				items := make([]api.Device, tt.items)
				for i := range items {
					items[i] = api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}}
				}
				metadata := api.ListMeta{RemainingItemCount: tt.remaining}
				if tt.wantRemaining {
					metadata.Continue = lo.ToPtr("next-page")
				}
				return jsonResponse(t, http.StatusOK, api.DeviceList{Items: items, Metadata: metadata})
			})

			count, err := countDevicesUsingEnrollmentCredential(context.Background(), c.ClientWithResponses, "credential-a")
			require.NoError(t, err)
			require.Equal(t, tt.wantCount, count)
			require.Len(t, rec.requests, tt.wantRequests)
		})
	}
}

func TestCountDevicesUsingEnrollmentCredentialReportsIncompletePagination(t *testing.T) {
	tests := []struct {
		name      string
		remaining *int64
	}{
		{
			name: "When the continue token has no remaining count it should fail",
		},
		{
			name:      "When the continue token has a zero remaining count it should fail",
			remaining: lo.ToPtr(int64(0)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
				require.Equal(t, "1", req.URL.Query().Get("limit"))
				require.Empty(t, req.URL.Query().Get("continue"))
				return jsonResponse(t, http.StatusOK, api.DeviceList{
					Items: []api.Device{
						{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}},
					},
					Metadata: api.ListMeta{
						Continue:           lo.ToPtr("next-page"),
						RemainingItemCount: tt.remaining,
					},
				})
			})

			_, err := countDevicesUsingEnrollmentCredential(context.Background(), c.ClientWithResponses, "credential-a")
			require.ErrorContains(t, err, "counting devices that use enrollment credential credential-a: incomplete pagination metadata")
			require.Len(t, rec.requests, 1, "the count must not scan additional pages")
		})
	}
}

func TestCountDevicesUsingEnrollmentCredentialReportsAPIError(t *testing.T) {
	c, _ := newRecordingClient(t, http.StatusInternalServerError, api.Status{
		Code:    http.StatusInternalServerError,
		Message: "listing devices failed",
	})

	_, err := countDevicesUsingEnrollmentCredential(context.Background(), c.ClientWithResponses, "credential-a")
	require.Error(t, err)
	require.Contains(t, err.Error(), "counting devices that use enrollment credential credential-a: failed")
	require.Contains(t, err.Error(), "listing devices failed")
}

func TestCountDevicesUsingEnrollmentCredentialReportsEmptyResponse(t *testing.T) {
	c, _ := newRecordingClientFunc(t, func(*http.Request) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
		}
	})

	_, err := countDevicesUsingEnrollmentCredential(context.Background(), c.ClientWithResponses, "credential-a")
	require.ErrorContains(t, err, "counting devices that use enrollment credential credential-a: empty response")
}

func TestCountDevicesUsingEnrollmentCredentialReportsTransportError(t *testing.T) {
	apiClient, err := apiclient.NewClientWithResponses("http://example.com", apiclient.WithHTTPClient(failingHTTPClient{}))
	require.NoError(t, err)

	_, err = countDevicesUsingEnrollmentCredential(context.Background(), apiClient, "credential-a")
	require.ErrorContains(t, err, "counting devices that use enrollment credential credential-a")
	require.ErrorContains(t, err, "transport failed")
}

func TestRevokeWithConfirmation(t *testing.T) {
	tests := []struct {
		name             string
		yes              bool
		answer           string
		listStatus       int
		csrStatus        int
		csrUnissued      bool
		csrEmptyResponse bool
		wantErr          []string
		wantMethods      []string
		wantPrompt       []string
		wantRevoked      bool
		wantNoPrompt     bool
	}{
		{
			name:        "When the user confirms it should revoke",
			answer:      "y\n",
			listStatus:  http.StatusOK,
			wantMethods: []string{http.MethodGet, http.MethodGet, http.MethodPost},
			wantPrompt:  []string{`is currently associated with 2 devices`, "Are you sure you want to continue?"},
			wantRevoked: true,
		},
		{
			name:        "When the user declines it should not revoke",
			answer:      "n\n",
			listStatus:  http.StatusOK,
			wantErr:     []string{"cancelled"},
			wantMethods: []string{http.MethodGet, http.MethodGet},
			wantPrompt:  []string{`is currently associated with 2 devices`},
		},
		{
			name:         "When --yes is set it should skip the prompt and revoke",
			yes:          true,
			listStatus:   http.StatusOK,
			wantMethods:  []string{http.MethodPost},
			wantRevoked:  true,
			wantNoPrompt: true,
		},
		{
			name:        "When counting devices fails it should prompt with an unknown count and revoke",
			answer:      "y\n",
			listStatus:  http.StatusInternalServerError,
			wantMethods: []string{http.MethodGet, http.MethodGet, http.MethodPost},
			wantPrompt:  []string{"unknown number of devices"},
			wantRevoked: true,
		},
		{
			name:        "When counting devices fails and the user declines it should not revoke",
			answer:      "n\n",
			listStatus:  http.StatusInternalServerError,
			wantErr:     []string{"cancelled"},
			wantMethods: []string{http.MethodGet, http.MethodGet},
			wantPrompt:  []string{"unknown number of devices"},
		},
		{
			name:        "When the answer is empty it should not revoke",
			answer:      "",
			listStatus:  http.StatusOK,
			wantErr:     []string{"failed to read confirmation from stdin"},
			wantMethods: []string{http.MethodGet, http.MethodGet},
			wantPrompt:  []string{`is currently associated with 2 devices`},
		},
		{
			name:         "When the CSR does not exist it should report the missing CSR before prompting",
			answer:       "n\n",
			csrStatus:    http.StatusNotFound,
			wantErr:      []string{"reading certificate signing request credential-a: failed", "not found"},
			wantMethods:  []string{http.MethodGet},
			wantNoPrompt: true,
		},
		{
			name:         "When the CSR is not issued it should report that before prompting",
			answer:       "n\n",
			csrUnissued:  true,
			wantErr:      []string{"certificate signing request credential-a is not an issued enrollment credential"},
			wantMethods:  []string{http.MethodGet},
			wantNoPrompt: true,
		},
		{
			name:             "When the CSR response is empty it should report that before prompting",
			answer:           "n\n",
			csrEmptyResponse: true,
			wantErr:          []string{"reading certificate signing request credential-a: empty response"},
			wantMethods:      []string{http.MethodGet},
			wantNoPrompt:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/certificatesigningrequests/credential-a":
					switch {
					case tt.csrStatus != 0:
						return jsonResponse(t, tt.csrStatus, api.Status{
							Code:    int32(tt.csrStatus),
							Message: "certificate signing request not found",
						})
					case tt.csrUnissued:
						return jsonResponse(t, http.StatusOK, api.CertificateSigningRequest{
							ApiVersion: api.CertificateSigningRequestAPIVersion,
							Kind:       api.CertificateSigningRequestKind,
						})
					case tt.csrEmptyResponse:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{},
							Body:       io.NopCloser(strings.NewReader("")),
						}
					default:
						cert := []byte("cert")
						return jsonResponse(t, http.StatusOK, api.CertificateSigningRequest{
							ApiVersion: api.CertificateSigningRequestAPIVersion,
							Kind:       api.CertificateSigningRequestKind,
							Status:     &api.CertificateSigningRequestStatus{Certificate: &cert},
						})
					}
				case req.Method == http.MethodGet && req.URL.Path == "/devices":
					status := tt.listStatus
					if status == 0 {
						status = http.StatusOK
					}
					if status != http.StatusOK {
						return jsonResponse(t, status, api.Status{
							Code:    int32(status),
							Message: "listing devices failed",
						})
					}
					return jsonResponse(t, http.StatusOK, api.DeviceList{
						Items: []api.Device{
							{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}},
						},
						Metadata: api.ListMeta{
							Continue:           lo.ToPtr("next-page"),
							RemainingItemCount: lo.ToPtr(int64(1)),
						},
					})
				case req.Method == http.MethodPost && req.URL.Path == "/certificatesigningrequests/credential-a/revocation":
					return jsonResponse(t, http.StatusOK, api.CertificateSigningRequest{
						ApiVersion: api.CertificateSigningRequestAPIVersion,
						Kind:       api.CertificateSigningRequestKind,
					})
				default:
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
					return nil
				}
			})

			o := DefaultRevokeOptions()
			o.Reason = "credential compromised"
			o.Yes = tt.yes

			var promptOut strings.Builder
			var resultOut strings.Builder
			streams := revokeStreams{
				confirm: confirmStreams{in: strings.NewReader(tt.answer), out: &promptOut},
				result:  &resultOut,
			}
			err := o.revokeWithConfirmation(context.Background(), c.ClientWithResponses, "credential-a", streams)

			if len(tt.wantErr) > 0 {
				require.Error(t, err)
				for _, want := range tt.wantErr {
					require.Contains(t, err.Error(), want)
				}
			} else {
				require.NoError(t, err)
			}

			require.Len(t, rec.requests, len(tt.wantMethods))
			for i, method := range tt.wantMethods {
				require.Equal(t, method, rec.requests[i].Method)
			}

			for _, want := range tt.wantPrompt {
				require.Contains(t, promptOut.String(), want)
			}
			if tt.wantNoPrompt {
				require.Empty(t, promptOut.String())
			} else {
				require.Contains(t, promptOut.String(), "(y/N): ")
			}
			if tt.wantRevoked {
				require.Contains(t, resultOut.String(), `Revoked certificate signing request "credential-a"`)
			} else {
				require.Empty(t, resultOut.String())
			}
		})
	}
}

func TestRevokeWithConfirmationSmallDeviceCounts(t *testing.T) {
	device := api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}}
	tests := []struct {
		name       string
		items      []api.Device
		metadata   api.ListMeta
		wantPrompt string
	}{
		{
			name:       "When no devices use the credential it should report zero",
			wantPrompt: "is not currently associated with any devices",
		},
		{
			name:       "When one device uses the credential it should report one",
			items:      []api.Device{device},
			wantPrompt: "is currently associated with 1 device",
		},
		{
			name:       "When two devices use the credential it should report two",
			items:      []api.Device{device},
			metadata:   api.ListMeta{Continue: lo.ToPtr("next-page"), RemainingItemCount: lo.ToPtr(int64(1))},
			wantPrompt: "is currently associated with 2 devices",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/certificatesigningrequests/credential-a":
					cert := []byte("cert")
					return jsonResponse(t, http.StatusOK, api.CertificateSigningRequest{
						ApiVersion: api.CertificateSigningRequestAPIVersion,
						Kind:       api.CertificateSigningRequestKind,
						Status:     &api.CertificateSigningRequestStatus{Certificate: &cert},
					})
				case req.Method == http.MethodGet && req.URL.Path == "/devices":
					return jsonResponse(t, http.StatusOK, api.DeviceList{Items: tt.items, Metadata: tt.metadata})
				default:
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
					return nil
				}
			})

			o := DefaultRevokeOptions()
			o.Reason = "credential compromised"
			var promptOut, resultOut strings.Builder
			streams := revokeStreams{
				confirm: confirmStreams{in: strings.NewReader("n\n"), out: &promptOut},
				result:  &resultOut,
			}
			err := o.revokeWithConfirmation(context.Background(), c.ClientWithResponses, "credential-a", streams)

			require.ErrorContains(t, err, "cancelled")
			require.Contains(t, promptOut.String(), tt.wantPrompt)
			require.NotContains(t, promptOut.String(), "unknown")
			require.Empty(t, resultOut.String())
			require.Len(t, rec.requests, 2)
		})
	}
}

func TestCmdRevokeConfirmation(t *testing.T) {
	tests := []struct {
		name          string
		answer        string
		devicesStatus int
		wantErr       string
		wantPrompt    string
		wantRevoked   bool
	}{
		{
			name:        "When the user confirms through the command it should revoke",
			answer:      "y\n",
			wantPrompt:  "is currently associated with 178 devices",
			wantRevoked: true,
		},
		{
			name:        "When the user declines through the command it should not revoke",
			answer:      "n\n",
			wantErr:     "cancelled",
			wantPrompt:  "is currently associated with 178 devices",
			wantRevoked: false,
		},
		{
			name:          "When the device count is unknown it should prompt and revoke",
			answer:        "y\n",
			devicesStatus: http.StatusInternalServerError,
			wantPrompt:    "unknown number of devices",
			wantRevoked:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				requests []recordedRevokeRequest
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record := recordedRevokeRequest{
					method:        r.Method,
					path:          r.URL.Path,
					fieldSelector: r.URL.Query().Get("fieldSelector"),
					limit:         r.URL.Query().Get("limit"),
				}
				if r.Body != nil {
					var body api.EnrollmentCertificateRevocationRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
						record.reason = body.Reason
					}
				}
				mu.Lock()
				requests = append(requests, record)
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/certificatesigningrequests/credential-a":
					cert := []byte("cert")
					writeJSON(t, w, api.CertificateSigningRequest{
						ApiVersion: api.CertificateSigningRequestAPIVersion,
						Kind:       api.CertificateSigningRequestKind,
						Status:     &api.CertificateSigningRequestStatus{Certificate: &cert},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/devices":
					if tt.devicesStatus != 0 && tt.devicesStatus != http.StatusOK {
						w.WriteHeader(tt.devicesStatus)
						writeJSON(t, w, api.Status{
							Code:    int32(tt.devicesStatus),
							Message: "listing devices failed",
						})
						return
					}
					writeJSON(t, w, api.DeviceList{
						Items: []api.Device{
							{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}},
						},
						Metadata: api.ListMeta{
							Continue:           lo.ToPtr("next-page"),
							RemainingItemCount: lo.ToPtr(int64(177)),
						},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/certificatesigningrequests/credential-a/revocation":
					writeJSON(t, w, api.CertificateSigningRequest{
						ApiVersion: api.CertificateSigningRequestAPIVersion,
						Kind:       api.CertificateSigningRequestKind,
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			configDir := t.TempDir()
			config := []byte("service:\n  server: " + server.URL + "\n")
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "client.yaml"), config, 0o600))

			cmd := NewCmdRevoke()
			cmd.SilenceErrors = true
			var output, errOutput bytes.Buffer
			cmd.SetIn(strings.NewReader(tt.answer))
			cmd.SetOut(&output)
			cmd.SetErr(&errOutput)
			cmd.SetArgs([]string{"--config-dir", configDir, "csr/credential-a", "--reason", "credential compromised"})

			err := cmd.ExecuteContext(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			require.Contains(t, errOutput.String(), tt.wantPrompt)
			require.Contains(t, errOutput.String(), "(y/N): ")
			if tt.wantRevoked {
				require.Contains(t, output.String(), `Revoked certificate signing request "credential-a"`)
			} else {
				require.Empty(t, output.String())
			}

			mu.Lock()
			defer mu.Unlock()
			wantRequests := 2
			if tt.wantRevoked {
				wantRequests = 3
			}
			require.Len(t, requests, wantRequests)
			require.Equal(t, http.MethodGet, requests[0].method)
			require.Equal(t, "/api/v1/certificatesigningrequests/credential-a", requests[0].path)
			require.Equal(t, http.MethodGet, requests[1].method)
			require.Equal(t, "/api/v1/devices", requests[1].path)
			require.Equal(t, "enrollmentCertificateName=credential-a", requests[1].fieldSelector)
			require.Equal(t, "1", requests[1].limit)
			if tt.wantRevoked {
				require.Equal(t, http.MethodPost, requests[2].method)
				require.Equal(t, "/api/v1/certificatesigningrequests/credential-a/revocation", requests[2].path)
				require.Equal(t, "credential compromised", requests[2].reason)
			}
		})
	}
}

func TestCmdRevokeMissingCSRDoesNotPrompt(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []recordedRevokeRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, recordedRevokeRequest{method: r.Method, path: r.URL.Path})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		writeJSON(t, w, api.Status{
			Code:    http.StatusNotFound,
			Message: `CertificateSigningRequest of name "not-a-csr" not found`,
		})
	}))
	defer server.Close()

	configDir := t.TempDir()
	config := []byte("service:\n  server: " + server.URL + "\n")
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "client.yaml"), config, 0o600))

	cmd := NewCmdRevoke()
	cmd.SilenceErrors = true
	var output, errOutput bytes.Buffer
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	cmd.SetArgs([]string{"--config-dir", configDir, "csr/not-a-csr", "--reason", "device compromised 2"})

	err := cmd.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "reading certificate signing request not-a-csr: failed")
	require.ErrorContains(t, err, "not found")
	require.Empty(t, output.String())
	require.Empty(t, errOutput.String(), "the command must not prompt for a missing CSR")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 1)
	require.Equal(t, http.MethodGet, requests[0].method)
	require.Equal(t, "/api/v1/certificatesigningrequests/not-a-csr", requests[0].path)
}

func TestCmdRevokeWithYesSkipsConfirmation(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []recordedRevokeRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, recordedRevokeRequest{method: r.Method, path: r.URL.Path})
		mu.Unlock()

		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/certificatesigningrequests/credential-a/revocation" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")
		writeJSON(t, w, api.CertificateSigningRequest{
			ApiVersion: api.CertificateSigningRequestAPIVersion,
			Kind:       api.CertificateSigningRequestKind,
		})
	}))
	defer server.Close()

	configDir := t.TempDir()
	config := []byte("service:\n  server: " + server.URL + "\n")
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "client.yaml"), config, 0o600))

	cmd := NewCmdRevoke()
	cmd.SilenceErrors = true
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	cmd.SetArgs([]string{"--config-dir", configDir, "csr/credential-a", "--reason", "credential compromised", "--yes"})

	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.Contains(t, output.String(), `Revoked certificate signing request "credential-a"`)
	require.Empty(t, errOutput.String())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 1)
}

type recordedRevokeRequest struct {
	method        string
	path          string
	fieldSelector string
	limit         string
	reason        string
}

type failingHTTPClient struct{}

func (failingHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport failed")
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload interface{}) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("writing JSON response: %v", err)
	}
}
