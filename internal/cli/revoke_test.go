package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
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

	output := captureStdout(t, func() {
		require.NoError(t, o.revoke(context.Background(), c.ClientWithResponses, "credential-a"))
	})

	require.Contains(t, output, "credential-a")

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

	err := o.revoke(context.Background(), c.ClientWithResponses, "credential-a")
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
		name     string
		devices  int
		expected string
	}{
		{
			name:     "When no devices use the credential it should say so",
			devices:  0,
			expected: `Revoking enrollment credential "credential-a" would not flag any devices. Are you sure you want to continue?`,
		},
		{
			name:     "When one device uses the credential it should use the singular",
			devices:  1,
			expected: `Revoking enrollment credential "credential-a" would flag 1 device that uses it. Are you sure you want to continue?`,
		},
		{
			name:     "When multiple devices use the credential it should report the count",
			devices:  178,
			expected: `Revoking enrollment credential "credential-a" would flag 178 devices that use it. Are you sure you want to continue?`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, revokeConfirmPrompt("credential-a", tt.devices))
		})
	}
}

func TestCountDevicesUsingEnrollmentCredential(t *testing.T) {
	c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "/devices", req.URL.Path)
		require.Equal(t, "enrollmentCertificateName=credential-a", req.URL.Query().Get("fieldSelector"))
		require.Equal(t, "1000", req.URL.Query().Get("limit"))

		switch req.URL.Query().Get("continue") {
		case "":
			return jsonResponse(t, http.StatusOK, api.DeviceList{
				Items: []api.Device{
					{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}},
					{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-b")}},
				},
				Metadata: api.ListMeta{Continue: lo.ToPtr("next-page")},
			})
		case "next-page":
			return jsonResponse(t, http.StatusOK, api.DeviceList{
				Items: []api.Device{
					{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-c")}},
				},
			})
		default:
			t.Fatalf("unexpected continue token %q", req.URL.Query().Get("continue"))
			return nil
		}
	})

	count, err := countDevicesUsingEnrollmentCredential(context.Background(), c.ClientWithResponses, "credential-a")
	require.NoError(t, err)
	require.Equal(t, 3, count)
	require.Len(t, rec.requests, 2)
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

func TestRevokeWithConfirmation(t *testing.T) {
	tests := []struct {
		name          string
		yes           bool
		answer        string
		listStatus    int
		wantErr       string
		wantRequests  []string
		wantPrompt    []string
		wantRevoked   bool
		wantPromptOut bool
	}{
		{
			name:          "When the user confirms it should revoke",
			answer:        "y\n",
			listStatus:    http.StatusOK,
			wantRequests:  []string{http.MethodGet, http.MethodPost},
			wantPrompt:    []string{`would flag 2 devices that use it`, "Are you sure you want to continue?"},
			wantRevoked:   true,
			wantPromptOut: true,
		},
		{
			name:          "When the user declines it should not revoke",
			answer:        "n\n",
			listStatus:    http.StatusOK,
			wantErr:       "cancelled",
			wantRequests:  []string{http.MethodGet},
			wantPrompt:    []string{`would flag 2 devices that use it`},
			wantPromptOut: true,
		},
		{
			name:          "When --yes is set it should skip the prompt and revoke",
			yes:           true,
			listStatus:    http.StatusOK,
			wantRequests:  []string{http.MethodPost},
			wantRevoked:   true,
			wantPromptOut: false,
		},
		{
			name:          "When counting devices fails it should not prompt or revoke",
			answer:        "y\n",
			listStatus:    http.StatusInternalServerError,
			wantErr:       "counting devices that use enrollment credential credential-a: failed",
			wantRequests:  []string{http.MethodGet},
			wantPromptOut: false,
		},
		{
			name:          "When the answer is empty it should not revoke",
			answer:        "",
			listStatus:    http.StatusOK,
			wantErr:       "failed to read confirmation from stdin",
			wantRequests:  []string{http.MethodGet},
			wantPromptOut: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClientFunc(t, func(req *http.Request) *http.Response {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/devices":
					if tt.listStatus != http.StatusOK {
						return jsonResponse(t, tt.listStatus, api.Status{
							Code:    int32(tt.listStatus),
							Message: "listing devices failed",
						})
					}
					return jsonResponse(t, http.StatusOK, api.DeviceList{
						Items: []api.Device{
							{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-a")}},
							{Metadata: api.ObjectMeta{Name: lo.ToPtr("device-b")}},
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
			var revokeOut string
			var err error
			if tt.wantRevoked {
				revokeOut = captureStdout(t, func() {
					err = o.revokeWithConfirmation(context.Background(), c.ClientWithResponses, "credential-a", strings.NewReader(tt.answer), &promptOut)
				})
			} else {
				err = o.revokeWithConfirmation(context.Background(), c.ClientWithResponses, "credential-a", strings.NewReader(tt.answer), &promptOut)
			}

			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			require.Len(t, rec.requests, len(tt.wantRequests))
			for i, method := range tt.wantRequests {
				require.Equal(t, method, rec.requests[i].Method)
			}

			for _, want := range tt.wantPrompt {
				require.Contains(t, promptOut.String(), want)
			}
			if tt.wantPromptOut {
				require.Contains(t, promptOut.String(), "(y/N): ")
			} else {
				require.Empty(t, promptOut.String())
			}
			if tt.wantRevoked {
				require.Contains(t, revokeOut, `Revoked certificate signing request "credential-a"`)
			}
		})
	}
}
