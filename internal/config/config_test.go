package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	deltaconfig "github.com/flightctl/flightctl/internal/delta_worker/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestEnrollmentSignerConfiguration(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		content    string
		wantSigner string
	}{
		{"When omitted it should keep the default", "{}", NewDefault().CA.DeviceEnrollmentSignerName},
		{"When explicitly empty it should load for consumers that do not require enrollment", "ca:\n  deviceEnrollmentSignerName: \"\"\n", ""},
		{"When configured it should retain the signer", "ca:\n  deviceEnrollmentSignerName: custom-enrollment\n", "custom-enrollment"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(testCase.content), 0600))
			cfg, err := LoadOrGenerate(path)
			require.NoError(t, err)
			require.Equal(t, testCase.wantSigner, cfg.CA.DeviceEnrollmentSignerName)
		})
	}
	t.Run("When the file is missing it should generate a valid default", func(t *testing.T) {
		cfg, err := LoadOrGenerate(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, err)
		require.Equal(t, NewDefault().CA.DeviceEnrollmentSignerName, cfg.CA.DeviceEnrollmentSignerName)
	})
	t.Run("When CA is nil it should preserve optional validation", func(t *testing.T) {
		cfg := NewDefault()
		cfg.CA = nil
		require.NoError(t, Validate(cfg))
	})
}

func TestConfig_String_ObfuscatesSensitiveData(t *testing.T) {
	cfg := &Config{
		Database: &dbConfig{
			Type:              "pgsql",
			Hostname:          "localhost",
			Port:              5432,
			Name:              "testdb",
			User:              "testuser",
			Password:          "secretpassword",
			MigrationUser:     "migrator",
			MigrationPassword: "migrationsecret",
		},
		KV: &kvConfig{
			Hostname: "redis-host",
			Port:     6379,
			Password: "redispassword",
		},
	}

	result := cfg.String()

	// Verify sensitive data is redacted
	if strings.Contains(result, "secretpassword") {
		t.Error("Database password should be redacted")
	}
	if strings.Contains(result, "migrationsecret") {
		t.Error("Migration password should be redacted")
	}
	if strings.Contains(result, "redispassword") {
		t.Error("KV password should be redacted")
	}

	// Verify redaction markers are present
	if !strings.Contains(result, "[REDACTED]") {
		t.Error("String() should contain [REDACTED] markers")
	}

	// Verify non-sensitive data is preserved
	if !strings.Contains(result, "localhost") {
		t.Error("Non-sensitive hostname should be preserved")
	}
	if !strings.Contains(result, "testuser") {
		t.Error("Non-sensitive username should be preserved")
	}
}

func TestConfig_String_RedactsAuthClientSecrets(t *testing.T) {
	oidcSecret := "oidc-secret-123"
	oauth2Secret := "oauth2-secret-456" //nolint:gosec // G101: These are test values, not real credentials
	openshiftSecret := "openshift-secret-789"
	aapSecret := "aap-secret-abc"
	pamSecret := "pam-secret-xyz"

	cfg := &Config{
		Auth: &authConfig{
			OIDC: &domain.OIDCProviderSpec{
				ProviderType: domain.Oidc,
				Issuer:       "https://example.com",
				ClientId:     "test-client-id",
				ClientSecret: oidcSecret,
			},
			OAuth2: &domain.OAuth2ProviderSpec{
				ProviderType:     domain.Oauth2,
				AuthorizationUrl: "https://example.com/auth",
				TokenUrl:         "https://example.com/token",
				UserinfoUrl:      "https://example.com/userinfo",
				ClientId:         "test-client-id",
				ClientSecret:     oauth2Secret,
			},
			OpenShift: &domain.OpenShiftProviderSpec{
				ProviderType:           domain.Openshift,
				ClusterControlPlaneUrl: lo.ToPtr("https://domain.example.com"),
				AuthorizationUrl:       lo.ToPtr("https://example.com/auth"),
				ClientId:               lo.ToPtr("test-client-id"),
				ClientSecret:           &openshiftSecret,
			},
			AAP: &domain.AapProviderSpec{
				ProviderType:     domain.Aap,
				ApiUrl:           "https://aap.example.com",
				AuthorizationUrl: "https://aap.example.com/auth",
				ClientId:         "test-client-id",
				ClientSecret:     aapSecret,
			},
			PAMOIDCIssuer: &PAMOIDCIssuer{
				Issuer:       "https://pam.example.com",
				ClientID:     "pam-client-id",
				ClientSecret: pamSecret,
				PAMService:   "flightctl",
			},
		},
	}

	result := cfg.String()

	// Verify all client secrets are redacted
	if strings.Contains(result, oidcSecret) {
		t.Error("OIDC client secret should be redacted")
	}
	if strings.Contains(result, oauth2Secret) {
		t.Error("OAuth2 client secret should be redacted")
	}
	if strings.Contains(result, openshiftSecret) {
		t.Error("OpenShift client secret should be redacted")
	}
	if strings.Contains(result, aapSecret) {
		t.Error("AAP client secret should be redacted")
	}
	if strings.Contains(result, pamSecret) {
		t.Error("PAM OIDC issuer client secret should be redacted")
	}

	// Verify redaction markers are present
	if !strings.Contains(result, "[REDACTED]") {
		t.Error("String() should contain [REDACTED] markers")
	}

	// Verify non-sensitive data is preserved
	if !strings.Contains(result, "test-client-id") {
		t.Error("Non-sensitive client ID should be preserved")
	}
	if !strings.Contains(result, "https://example.com") {
		t.Error("Non-sensitive issuer URL should be preserved")
	}
}

func TestConfig_String_DoesNotMutateOriginal(t *testing.T) {
	oidcSecret := "original-secret"
	cfg := &Config{
		Auth: &authConfig{
			OIDC: &domain.OIDCProviderSpec{
				ProviderType: domain.Oidc,
				Issuer:       "https://example.com",
				ClientId:     "test-client-id",
				ClientSecret: oidcSecret,
			},
		},
	}

	// Call String() multiple times
	_ = cfg.String()
	_ = cfg.String()

	// Verify original config is not mutated
	if cfg.Auth.OIDC.ClientSecret != oidcSecret {
		t.Errorf("Original client secret should not be mutated, got: %s, want: %s", cfg.Auth.OIDC.ClientSecret, oidcSecret)
	}
}

func TestConfig_String_HandlesNilAuthConfig(t *testing.T) {
	cfg := &Config{
		Database: &dbConfig{
			Type:     "pgsql",
			Hostname: "localhost",
		},
		Auth: nil,
	}

	result := cfg.String()

	// Should not panic and should still produce valid JSON
	if !strings.Contains(result, "localhost") {
		t.Error("Should handle nil auth config gracefully")
	}
}

func TestConfig_String_HandlesEmptyClientSecrets(t *testing.T) {
	cfg := &Config{
		Auth: &authConfig{
			OIDC: &domain.OIDCProviderSpec{
				ProviderType: domain.Oidc,
				Issuer:       "https://example.com",
				ClientId:     "test-client-id",
				ClientSecret: "", // No secret configured
			},
			OAuth2: &domain.OAuth2ProviderSpec{
				ProviderType:     domain.Oauth2,
				AuthorizationUrl: "https://example.com/auth",
				TokenUrl:         "https://example.com/token",
				UserinfoUrl:      "https://example.com/userinfo",
				ClientId:         "test-client-id",
				ClientSecret:     "", // No secret configured
			},
		},
	}

	result := cfg.String()

	// Should not panic with empty secrets
	if !strings.Contains(result, "test-client-id") {
		t.Error("Should handle empty client secrets gracefully")
	}
}

func TestVulnerabilityConfig_BackendJSONRoundTrip(t *testing.T) {
	var v VulnerabilityConfig
	if err := json.Unmarshal([]byte(`{"backend":"trustify"}`), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v.Backend != VulnerabilityBackendTrustify {
		t.Errorf("When backend is set in JSON it should deserialize to the enum, got %q", v.Backend)
	}

	out, err := json.Marshal(VulnerabilityConfig{Backend: VulnerabilityBackendTrustify})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"backend":"trustify"`) {
		t.Errorf("When backend is set it should serialize to JSON, got %s", out)
	}
}

func TestApplyVulnerabilityReportingEnvVarOverrides_Backend(t *testing.T) {
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_BACKEND", "trustify")

	c := &Config{}
	applyVulnerabilityReportingEnvVarOverrides(c)

	if c.VulnerabilityReporting == nil {
		t.Fatal("When the backend env var is set it should initialize VulnerabilityReporting")
	}
	if c.VulnerabilityReporting.Backend != VulnerabilityBackendTrustify {
		t.Errorf("When the backend env var is set it should populate Backend, got %q", c.VulnerabilityReporting.Backend)
	}
}

func TestVulnerabilityConfig_QuayJSONRoundTrip(t *testing.T) {
	var v VulnerabilityConfig
	in := `{"backend":"quay","quay":{"endpoint":"https://quay.io","token":"tok","maxConcurrentRequests":7}}`
	if err := json.Unmarshal([]byte(in), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v.Backend != VulnerabilityBackendQuay {
		t.Errorf("When backend is quay it should deserialize to the enum, got %q", v.Backend)
	}
	if v.Quay == nil {
		t.Fatal("When a quay block is present it should deserialize into Quay")
	}
	if v.Quay.Endpoint != "https://quay.io" {
		t.Errorf("Quay endpoint = %q, want https://quay.io", v.Quay.Endpoint)
	}
	if string(v.Quay.Token) != "tok" {
		t.Errorf("Quay token = %q, want tok", string(v.Quay.Token))
	}
	if v.Quay.MaxConcurrentRequests != 7 {
		t.Errorf("Quay maxConcurrentRequests = %d, want 7", v.Quay.MaxConcurrentRequests)
	}

	out, err := json.Marshal(VulnerabilityConfig{Backend: VulnerabilityBackendQuay})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"backend":"quay"`) {
		t.Errorf("When backend is quay it should serialize to JSON, got %s", out)
	}
}

func TestVulnerabilityConfig_EffectiveBackend(t *testing.T) {
	tests := []struct {
		name string
		cfg  VulnerabilityConfig
		want VulnerabilityBackend
	}{
		{
			name: "When backend is set explicitly it should be returned",
			cfg:  VulnerabilityConfig{Backend: VulnerabilityBackendQuay, Trustify: &TrustifyConfig{}},
			want: VulnerabilityBackendQuay,
		},
		{
			name: "When backend is empty and a Trustify block with endpoint is present it should default to trustify",
			cfg:  VulnerabilityConfig{Trustify: &TrustifyConfig{Endpoint: "https://trustify.example.com"}},
			want: VulnerabilityBackendTrustify,
		},
		{
			name: "When backend is empty and no Trustify block is present it should be empty",
			cfg:  VulnerabilityConfig{},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.EffectiveBackend(); got != tt.want {
				t.Errorf("EffectiveBackend() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplyVulnerabilityReportingEnvVarOverrides_Quay(t *testing.T) {
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_BACKEND", "quay")
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_ENDPOINT", "https://quay.example.com")
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_TOKEN", "secret-token")
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_MAX_CONCURRENT_REQUESTS", "9")

	c := &Config{}
	applyVulnerabilityReportingEnvVarOverrides(c)

	if c.VulnerabilityReporting == nil || c.VulnerabilityReporting.Quay == nil {
		t.Fatal("When quay env vars are set it should initialize VulnerabilityReporting.Quay")
	}
	if c.VulnerabilityReporting.Backend != VulnerabilityBackendQuay {
		t.Errorf("Backend = %q, want quay", c.VulnerabilityReporting.Backend)
	}
	q := c.VulnerabilityReporting.Quay
	if q.Endpoint != "https://quay.example.com" {
		t.Errorf("Quay endpoint = %q", q.Endpoint)
	}
	if string(q.Token) != "secret-token" {
		t.Errorf("Quay token = %q", string(q.Token))
	}
	if q.MaxConcurrentRequests != 9 {
		t.Errorf("Quay maxConcurrentRequests = %d, want 9", q.MaxConcurrentRequests)
	}
}

func TestApplyVulnerabilityReportingEnvVarOverrides_QuayInvalidMaxConcurrent(t *testing.T) {
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_ENDPOINT", "https://quay.example.com")
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_MAX_CONCURRENT_REQUESTS", "not-a-number")

	c := &Config{}
	applyVulnerabilityReportingEnvVarOverrides(c)

	if c.VulnerabilityReporting == nil || c.VulnerabilityReporting.Quay == nil {
		t.Fatal("When a quay env var is set it should initialize VulnerabilityReporting.Quay")
	}
	if c.VulnerabilityReporting.Quay.MaxConcurrentRequests != 0 {
		t.Errorf("When maxConcurrentRequests is invalid it should be ignored, got %d", c.VulnerabilityReporting.Quay.MaxConcurrentRequests)
	}
}

func TestApplyVulnerabilityReportingDefaults_QuayMaxConcurrent(t *testing.T) {
	c := &Config{VulnerabilityReporting: &VulnerabilityConfig{Quay: &QuayConfig{Endpoint: "https://quay.io"}}}
	applyVulnerabilityReportingDefaults(c)

	if c.VulnerabilityReporting.Quay.MaxConcurrentRequests != DefaultQuayMaxConcurrentRequests {
		t.Errorf("When maxConcurrentRequests is unset it should default to %d, got %d",
			DefaultQuayMaxConcurrentRequests, c.VulnerabilityReporting.Quay.MaxConcurrentRequests)
	}

	// An explicit value must be preserved.
	c2 := &Config{VulnerabilityReporting: &VulnerabilityConfig{Quay: &QuayConfig{MaxConcurrentRequests: 3}}}
	applyVulnerabilityReportingDefaults(c2)
	if c2.VulnerabilityReporting.Quay.MaxConcurrentRequests != 3 {
		t.Errorf("When maxConcurrentRequests is set it should be preserved, got %d", c2.VulnerabilityReporting.Quay.MaxConcurrentRequests)
	}
}

func TestApplyVulnerabilityReportingEnvVarOverrides_InvalidBackend(t *testing.T) {
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_BACKEND", "typo")

	c := &Config{}
	applyVulnerabilityReportingEnvVarOverrides(c)

	if c.VulnerabilityReporting != nil && c.VulnerabilityReporting.Backend != "" {
		t.Errorf("When backend env var is invalid it should be ignored, got %q", c.VulnerabilityReporting.Backend)
	}
}

func TestApplyVulnerabilityReportingEnvVarOverrides_NegativeMaxConcurrent(t *testing.T) {
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_ENDPOINT", "https://quay.example.com")
	t.Setenv("FLIGHTCTL_VULNERABILITY_REPORTING_QUAY_MAX_CONCURRENT_REQUESTS", "-5")

	c := &Config{}
	applyVulnerabilityReportingEnvVarOverrides(c)

	if c.VulnerabilityReporting == nil || c.VulnerabilityReporting.Quay == nil {
		t.Fatal("When a quay env var is set it should initialize VulnerabilityReporting.Quay")
	}
	if c.VulnerabilityReporting.Quay.MaxConcurrentRequests != 0 {
		t.Errorf("When maxConcurrentRequests is negative it should be ignored, got %d", c.VulnerabilityReporting.Quay.MaxConcurrentRequests)
	}
}

func TestVulnerabilityBackend_UnmarshalJSON_Invalid(t *testing.T) {
	var v VulnerabilityConfig
	in := `{"backend":"invalid-backend"}`
	err := json.Unmarshal([]byte(in), &v)
	if err == nil {
		t.Fatal("When backend is invalid it should error during unmarshal")
	}
	if !strings.Contains(err.Error(), "unknown vulnerability backend") {
		t.Errorf("Error should mention unknown backend, got: %v", err)
	}
}

func TestVulnerabilityConfig_Validate_NegativeMaxConcurrent(t *testing.T) {
	v := &VulnerabilityConfig{
		Quay: &QuayConfig{
			Endpoint:              "https://quay.io",
			MaxConcurrentRequests: -5,
		},
	}
	err := v.Validate()
	if err == nil {
		t.Fatal("When maxConcurrentRequests is negative Validate should error")
	}
	if !strings.Contains(err.Error(), "non-negative") {
		t.Errorf("Error should mention non-negative requirement, got: %v", err)
	}
}

func TestVulnerabilityConfig_Validate_ValidConfig(t *testing.T) {
	v := &VulnerabilityConfig{
		Backend: VulnerabilityBackendQuay,
		Quay: &QuayConfig{
			Endpoint:              "https://quay.io",
			MaxConcurrentRequests: 5,
		},
	}
	err := v.Validate()
	if err != nil {
		t.Errorf("Valid config should not error, got: %v", err)
	}
}

func writeTempConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
	return path
}

func TestLoadOrGenerateDeltaGenerationDefaultRepository(t *testing.T) {
	t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_USERNAME", "")
	t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_PASSWORD", "")

	t.Run("When YAML has registry and repository it should load them and ignore username and password", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  defaultRepository:
    registry: my-registry.com
    repository: my-org/diffs
    scheme: https
    skipServerVerification: true
    username: from-yaml
    password: from-yaml-secret
`)
		cfg, err := LoadOrGenerate(path)
		require.NoError(t, err)
		require.NotNil(t, cfg.DeltaGeneration)
		require.NotNil(t, cfg.DeltaGeneration.DefaultRepository)
		dr := cfg.DeltaGeneration.DefaultRepository
		require.Equal(t, "my-registry.com", dr.Registry)
		require.Equal(t, "my-org/diffs", lo.FromPtr(dr.Repository))
		require.Equal(t, "https", lo.FromPtr(dr.Scheme))
		require.True(t, lo.FromPtr(dr.SkipServerVerification))
		require.Empty(t, dr.Username)
		require.Empty(t, string(dr.Password))
	})

	t.Run("When YAML has namespace it should load it", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  defaultRepository:
    registry: my-registry.com
    namespace: my-org
`)
		cfg, err := LoadOrGenerate(path)
		require.NoError(t, err)
		require.Equal(t, "my-org", lo.FromPtr(cfg.DeltaGeneration.DefaultRepository.Namespace))
	})

	t.Run("When env vars are set it should populate username and password", func(t *testing.T) {
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_USERNAME", "delta-user")
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_PASSWORD", "delta-pass")
		path := writeTempConfig(t, `
deltaGeneration:
  defaultRepository:
    registry: my-registry.com
    repository: my-org/diffs
`)
		cfg, err := LoadOrGenerate(path)
		require.NoError(t, err)
		dr := cfg.DeltaGeneration.DefaultRepository
		require.Equal(t, "delta-user", dr.Username)
		require.Equal(t, "delta-pass", string(dr.Password))
	})

	t.Run("When env vars are set without YAML deltaGeneration it should leave delta generation unconfigured", func(t *testing.T) {
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_USERNAME", "delta-user")
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_PASSWORD", "delta-pass")
		path := writeTempConfig(t, "{}\n")
		cfg, err := LoadOrGenerate(path)
		require.NoError(t, err)
		require.Nil(t, cfg.DeltaGeneration)
	})

	t.Run("When an explicit repository lacks a registry it should fail even with credentials", func(t *testing.T) {
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_USERNAME", "delta-user")
		t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_PASSWORD", "delta-pass")
		path := writeTempConfig(t, `
deltaGeneration:
  defaultRepository:
    repository: my-org/diffs
`)
		_, err := LoadOrGenerate(path)
		require.ErrorContains(t, err, "deltaGeneration.defaultRepository.registry")
	})
}

func TestLoadOrGenerateDeltaGenerationWithoutDefaultRepository(t *testing.T) {
	t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_USERNAME", "delta-user")
	t.Setenv("DELTA_GENERATION_DEFAULT_REPOSITORY_PASSWORD", "delta-pass")
	path := writeTempConfig(t, `
deltaGeneration:
  maxConcurrentDeltaGenerations: 4
`)
	cfg, err := LoadOrGenerate(path)
	require.NoError(t, err)
	require.NotNil(t, cfg.DeltaGeneration)
	require.Nil(t, cfg.DeltaGeneration.DefaultRepository)
	require.Equal(t, 4, cfg.DeltaGeneration.EffectiveMaxConcurrentDeltaGenerations())
}

func TestEffectiveMaxConcurrentDeltaGenerations(t *testing.T) {
	t.Run("When config is omitted it should default to 2", func(t *testing.T) {
		require.Equal(t, 2, (*deltaconfig.DeltaGenerationConfig)(nil).EffectiveMaxConcurrentDeltaGenerations())
		require.Equal(t, 2, (&deltaconfig.DeltaGenerationConfig{}).EffectiveMaxConcurrentDeltaGenerations())
	})

	t.Run("When value is 0 or negative it should default to 2", func(t *testing.T) {
		require.Equal(t, 2, (&deltaconfig.DeltaGenerationConfig{MaxConcurrentDeltaGenerations: 0}).EffectiveMaxConcurrentDeltaGenerations())
		require.Equal(t, 2, (&deltaconfig.DeltaGenerationConfig{MaxConcurrentDeltaGenerations: -1}).EffectiveMaxConcurrentDeltaGenerations())
	})

	t.Run("When YAML sets maxConcurrentDeltaGenerations to 4 it should be 4", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  maxConcurrentDeltaGenerations: 4
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, 4, cfg.DeltaGeneration.EffectiveMaxConcurrentDeltaGenerations())
	})

	t.Run("When NewDefault it should Effective 2", func(t *testing.T) {
		require.Equal(t, 2, NewDefault().DeltaGeneration.EffectiveMaxConcurrentDeltaGenerations())
	})

	t.Run("When value exceeds the limit it should cap", func(t *testing.T) {
		require.Equal(t, 32, (&deltaconfig.DeltaGenerationConfig{MaxConcurrentDeltaGenerations: 1000}).EffectiveMaxConcurrentDeltaGenerations())
	})
}

func TestEffectiveTimeout(t *testing.T) {
	t.Run("When config is omitted it should default to 30m", func(t *testing.T) {
		require.Equal(t, 30*time.Minute, (*deltaconfig.DeltaGenerationConfig)(nil).EffectiveTimeout())
		require.Equal(t, 30*time.Minute, (&deltaconfig.DeltaGenerationConfig{}).EffectiveTimeout())
	})

	t.Run("When timeout is zero or negative it should default to 30m", func(t *testing.T) {
		require.Equal(t, 30*time.Minute, (&deltaconfig.DeltaGenerationConfig{Timeout: 0}).EffectiveTimeout())
		require.Equal(t, 30*time.Minute, (&deltaconfig.DeltaGenerationConfig{Timeout: util.Duration(-1)}).EffectiveTimeout())
	})

	t.Run("When YAML sets timeout to 15m it should be 15m", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  timeout: 15m
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, 15*time.Minute, cfg.DeltaGeneration.EffectiveTimeout())
	})
}

func TestEffectiveCompletionTimeout(t *testing.T) {
	t.Run("When config is omitted it should default to 10m", func(t *testing.T) {
		require.Equal(t, 10*time.Minute, (*deltaconfig.DeltaGenerationConfig)(nil).EffectiveCompletionTimeout())
		require.Equal(t, 10*time.Minute, (&deltaconfig.DeltaGenerationConfig{}).EffectiveCompletionTimeout())
	})

	t.Run("When completion timeout is zero or negative it should default to 10m", func(t *testing.T) {
		require.Equal(t, 10*time.Minute, (&deltaconfig.DeltaGenerationConfig{CompletionTimeout: 0}).EffectiveCompletionTimeout())
		require.Equal(t, 10*time.Minute, (&deltaconfig.DeltaGenerationConfig{CompletionTimeout: util.Duration(-1)}).EffectiveCompletionTimeout())
	})

	t.Run("When YAML sets completion timeout to 2m it should be 2m", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  completionTimeout: 2m
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, 2*time.Minute, cfg.DeltaGeneration.EffectiveCompletionTimeout())
	})
}

func TestEffectiveMaxWaitForDelta(t *testing.T) {
	t.Run("When config is omitted it should return nil deadline", func(t *testing.T) {
		require.Nil(t, (*deltaconfig.DeltaGenerationConfig)(nil).EffectiveMaxWaitForDelta())
		require.Nil(t, (&deltaconfig.DeltaGenerationConfig{}).EffectiveMaxWaitForDelta())
	})

	t.Run("When YAML omits maxWaitForDelta it should return nil deadline", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  timeout: 15m
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		require.Nil(t, cfg.DeltaGeneration.EffectiveMaxWaitForDelta())
	})

	t.Run("When YAML sets maxWaitForDelta to 0s it should return a zero deadline", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  maxWaitForDelta: 0s
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		got := cfg.DeltaGeneration.EffectiveMaxWaitForDelta()
		require.NotNil(t, got)
		require.Equal(t, time.Duration(0), *got)
	})

	t.Run("When YAML sets maxWaitForDelta to 10m it should return 10m", func(t *testing.T) {
		path := writeTempConfig(t, `
deltaGeneration:
  maxWaitForDelta: 10m
`)
		cfg, err := Load(path)
		require.NoError(t, err)
		got := cfg.DeltaGeneration.EffectiveMaxWaitForDelta()
		require.NotNil(t, got)
		require.Equal(t, 10*time.Minute, *got)
	})
}

func TestDefaultRepositoryConfigOciRepoSpec(t *testing.T) {
	t.Run("When registry is empty it should return nil", func(t *testing.T) {
		spec, err := (&deltaconfig.DefaultRepositoryConfig{}).OciRepoSpec()
		require.NoError(t, err)
		require.Nil(t, spec)
		spec, err = (*deltaconfig.DefaultRepositoryConfig)(nil).OciRepoSpec()
		require.NoError(t, err)
		require.Nil(t, spec)
	})

	t.Run("When username and password are set it should carry Docker auth", func(t *testing.T) {
		spec, err := (&deltaconfig.DefaultRepositoryConfig{
			Registry:   "my-registry.com",
			Repository: lo.ToPtr("my-org/diffs"),
			Username:   "delta-user",
			Password:   "delta-pass",
		}).OciRepoSpec()
		require.NoError(t, err)
		require.NotNil(t, spec)
		require.Equal(t, domain.OciRepoAccessModeReadWrite, lo.FromPtr(spec.AccessMode))
		require.Equal(t, "my-registry.com", spec.Registry)
		require.Equal(t, "my-org/diffs", lo.FromPtr(spec.Repository))
		require.NotNil(t, spec.OciAuth)
		docker, err := spec.OciAuth.AsDockerAuth()
		require.NoError(t, err)
		require.Equal(t, "delta-user", docker.Username)
		require.Equal(t, "delta-pass", docker.Password)
	})

	t.Run("When scheme is set it should copy it onto the OCI spec", func(t *testing.T) {
		spec, err := (&deltaconfig.DefaultRepositoryConfig{
			Registry: "my-registry.com",
			Scheme:   lo.ToPtr("http"),
		}).OciRepoSpec()
		require.NoError(t, err)
		require.NotNil(t, spec)
		require.Equal(t, domain.OciRepoSpecScheme("http"), lo.FromPtr(spec.Scheme))
		require.Nil(t, spec.OciAuth)
	})

	t.Run("When only username is set it should return an error", func(t *testing.T) {
		_, err := (&deltaconfig.DefaultRepositoryConfig{
			Registry: "my-registry.com",
			Username: "delta-user",
		}).OciRepoSpec()
		require.ErrorContains(t, err, "username and password must be configured together")
	})

	t.Run("When only password is set it should return an error", func(t *testing.T) {
		_, err := (&deltaconfig.DefaultRepositoryConfig{
			Registry: "my-registry.com",
			Password: "delta-pass",
		}).OciRepoSpec()
		require.ErrorContains(t, err, "username and password must be configured together")
	})
}

func TestConfig_String_RedactsDeltaGenerationDefaultRepositoryCaCrt(t *testing.T) {
	caCrt := "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t"
	cfg := &Config{
		DeltaGeneration: &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry: "my-registry.com",
				CaCrt:    lo.ToPtr(caCrt),
			},
		},
	}

	result := cfg.String()

	if strings.Contains(result, caCrt) {
		t.Error("default repository CA certificate should be redacted")
	}
	if !strings.Contains(result, "[REDACTED]") {
		t.Error("String() should contain [REDACTED] markers")
	}
	if !strings.Contains(result, "my-registry.com") {
		t.Error("non-sensitive registry hostname should be preserved")
	}
}

func TestValidateDeltaGenerationDefaultRepository(t *testing.T) {
	t.Run("When only registry is set and invalid it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry: "not a valid host",
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When repository and namespace are both set it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry:   "my-registry.com",
				Repository: lo.ToPtr("my-org/diffs"),
				Namespace:  lo.ToPtr("my-org"),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When credentials are set without registry it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Username: "delta-user",
				Password: "delta-pass",
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When scheme is invalid it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry: "my-registry.com",
				Scheme:   lo.ToPtr("ftp"),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When repository is set without registry it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Repository: lo.ToPtr("my-org/diffs"),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When namespace is set without registry it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Namespace: lo.ToPtr("my-org"),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When skipServerVerification is set without registry it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				SkipServerVerification: lo.ToPtr(true),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When registry is invalid it should fail", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry:   "not a valid host",
				Repository: lo.ToPtr("my-org/diffs"),
			},
		}
		require.Error(t, Validate(cfg))
	})

	t.Run("When only repository is set it should pass", func(t *testing.T) {
		cfg := NewDefault()
		cfg.DeltaGeneration = &deltaconfig.DeltaGenerationConfig{
			DefaultRepository: &deltaconfig.DefaultRepositoryConfig{
				Registry:   "my-registry.com",
				Repository: lo.ToPtr("my-org/diffs"),
			},
		}
		require.NoError(t, Validate(cfg))
	})
}

func TestValidateImageBuilderWorkerTimeouts(t *testing.T) {
	tests := []struct {
		name          string
		imageTimeout  time.Duration
		wantErrorText string
	}{
		{
			name:          "When imageBuilderTimeout is zero it should fail",
			imageTimeout:  0,
			wantErrorText: "imageBuilderWorker.imageBuilderTimeout must be greater than 0",
		},
		{
			name:          "When imageBuilderTimeout is negative it should fail",
			imageTimeout:  -time.Second,
			wantErrorText: "imageBuilderWorker.imageBuilderTimeout must be greater than 0",
		},
		{
			name:         "When imageBuilderTimeout is positive it should pass",
			imageTimeout: 5 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewDefault()
			cfg.ImageBuilderWorker.ImageBuilderTimeout = util.Duration(tt.imageTimeout)

			err := Validate(cfg)
			if tt.wantErrorText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErrorText)
		})
	}
}

func TestValidatePeriodicLabelMappingScanTaskConfig(t *testing.T) {
	tests := []struct {
		name          string
		pageSize      *int
		timeBudget    *util.Duration
		wantErrorText string
	}{
		{name: "When mapping scan settings are omitted it should pass"},
		{name: "When page size is one it should pass", pageSize: lo.ToPtr(1)},
		{name: "When page size is the maximum it should pass", pageSize: lo.ToPtr(1000)},
		{name: "When time budget is positive it should pass", timeBudget: lo.ToPtr(util.Duration(time.Second))},
		{name: "When page size is zero it should fail", pageSize: lo.ToPtr(0), wantErrorText: "periodic.tasks.labelMappingScan.pageSize must be between 1 and 1000"},
		{name: "When page size is negative it should fail", pageSize: lo.ToPtr(-1), wantErrorText: "periodic.tasks.labelMappingScan.pageSize must be between 1 and 1000"},
		{name: "When page size exceeds the device list maximum it should fail", pageSize: lo.ToPtr(1001), wantErrorText: "periodic.tasks.labelMappingScan.pageSize must be between 1 and 1000"},
		{name: "When explicit time budget is zero it should fail", timeBudget: lo.ToPtr(util.Duration(0)), wantErrorText: "periodic.tasks.labelMappingScan.timeBudget must be greater than 0"},
		{name: "When explicit time budget is negative it should fail", timeBudget: lo.ToPtr(util.Duration(-time.Second)), wantErrorText: "periodic.tasks.labelMappingScan.timeBudget must be greater than 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Periodic: &periodicConfig{Tasks: periodicTasksConfig{LabelMappingScan: periodicLabelMappingScanTaskConfig{
				PageSize:   tc.pageSize,
				TimeBudget: tc.timeBudget,
			}}}}

			err := Validate(cfg)
			if tc.wantErrorText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErrorText)
		})
	}
}

func TestValidatePeriodicDeviceEndpointBackfill(t *testing.T) {
	for _, tc := range []struct {
		name      string
		settings  string
		wantError string
	}{
		{name: "When settings are omitted it should accept defaults", settings: `{}`},
		{name: "When valid overrides are set it should accept them", settings: `{"schedule":{"interval":"30s"},"pageSize":1000,"timeBudget":"15s"}`},
		{name: "When page size is zero it should fail", settings: `{"pageSize":0}`, wantError: "pageSize must be between 1 and 1000"},
		{name: "When page size exceeds the device list maximum it should fail", settings: `{"pageSize":1001}`, wantError: "pageSize must be between 1 and 1000"},
		{name: "When the budget leaves no time for work it should fail", settings: `{"timeBudget":"3s"}`, wantError: "timeBudget must be greater than 3s"},
		{name: "When the schedule is negative it should fail", settings: `{"schedule":{"interval":"-1s"}}`, wantError: "schedule.interval must not be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			require.NoError(t, json.Unmarshal([]byte(`{"periodic":{"tasks":{"deviceEndpointBackfill":`+tc.settings+`}}}`), &cfg))
			err := Validate(&cfg)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "periodic.tasks.deviceEndpointBackfill."+tc.wantError)
			}
		})
	}
}

func TestValidateFirmwareAcquisition(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	org := uuid.NewString()
	valid := firmwarepolicy.AcquisitionAuthorization{
		Organization: org, Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest,
	}
	require.NoError(t, Validate(&Config{FirmwareAcquisition: []firmwarepolicy.AcquisitionAuthorization{valid}}))

	for _, tc := range []struct {
		name  string
		entry firmwarepolicy.AcquisitionAuthorization
	}{
		{"missing organization", firmwarepolicy.AcquisitionAuthorization{Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"missing device", firmwarepolicy.AcquisitionAuthorization{Organization: org, Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"missing profile", firmwarepolicy.AcquisitionAuthorization{Organization: org, Device: "device", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"missing revision", firmwarepolicy.AcquisitionAuthorization{Organization: org, Device: "device", Profile: "orin", DescriptorDigest: digest}},
		{"uppercase organization", firmwarepolicy.AcquisitionAuthorization{Organization: strings.ToUpper(org), Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"padded organization", firmwarepolicy.AcquisitionAuthorization{Organization: " " + org + " ", Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"non UUID organization", firmwarepolicy.AcquisitionAuthorization{Organization: "org", Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: digest}},
		{"invalid descriptor digest", firmwarepolicy.AcquisitionAuthorization{Organization: org, Device: "device", Profile: "orin", ProfileRevision: "lab", DescriptorDigest: "not-a-digest"}},
	} {
		t.Run("When "+tc.name+" it should reject the config", func(t *testing.T) {
			require.Error(t, Validate(&Config{FirmwareAcquisition: []firmwarepolicy.AcquisitionAuthorization{tc.entry}}))
		})
	}
}

func TestValidatePeriodicPackageModeTemplateMigrationConfig(t *testing.T) {
	tests := []struct {
		name          string
		pageSize      *int32
		batchSize     *int
		timeBudget    *util.Duration
		wantErrorText string
	}{
		{name: "When migration settings are omitted it should pass"},
		{name: "When page size is one it should pass", pageSize: lo.ToPtr(int32(1))},
		{name: "When page size is the maximum it should pass", pageSize: lo.ToPtr(int32(1000))},
		{name: "When batch size is one it should pass", batchSize: lo.ToPtr(1)},
		{name: "When time budget is positive it should pass", timeBudget: lo.ToPtr(util.Duration(time.Second))},
		{name: "When page size is zero it should fail", pageSize: lo.ToPtr(int32(0)), wantErrorText: "periodic.tasks.packageModeTemplateMigration.pageSize must be between 1 and 1000"},
		{name: "When page size is negative it should fail", pageSize: lo.ToPtr(int32(-1)), wantErrorText: "periodic.tasks.packageModeTemplateMigration.pageSize must be between 1 and 1000"},
		{name: "When page size exceeds the fleet list maximum it should fail", pageSize: lo.ToPtr(int32(1001)), wantErrorText: "periodic.tasks.packageModeTemplateMigration.pageSize must be between 1 and 1000"},
		{name: "When batch size is zero it should fail", batchSize: lo.ToPtr(0), wantErrorText: "periodic.tasks.packageModeTemplateMigration.batchSize must be at least 1"},
		{name: "When batch size is negative it should fail", batchSize: lo.ToPtr(-1), wantErrorText: "periodic.tasks.packageModeTemplateMigration.batchSize must be at least 1"},
		{name: "When explicit time budget is zero it should fail", timeBudget: lo.ToPtr(util.Duration(0)), wantErrorText: "periodic.tasks.packageModeTemplateMigration.timeBudget must be greater than 0"},
		{name: "When explicit time budget is negative it should fail", timeBudget: lo.ToPtr(util.Duration(-time.Second)), wantErrorText: "periodic.tasks.packageModeTemplateMigration.timeBudget must be greater than 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Periodic: &periodicConfig{Tasks: periodicTasksConfig{
				PackageModeTemplateMigration: periodicPackageModeTemplateMigrationTaskConfig{
					PageSize:   tc.pageSize,
					BatchSize:  tc.batchSize,
					TimeBudget: tc.timeBudget,
				},
			}}}

			err := Validate(cfg)
			if tc.wantErrorText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErrorText)
		})
	}
}

func TestValidatePeriodicPackageModeTemplateMigrationReverseConfig(t *testing.T) {
	tests := []struct {
		name          string
		enabled       *bool
		reverse       periodicPackageModeTemplateMigrationReverseConfig
		wantErrorText string
	}{
		{name: "When reverse is omitted it should pass"},
		{name: "When the task is explicitly enabled it should pass", enabled: lo.ToPtr(true)},
		{name: "When the task is disabled it should pass", enabled: lo.ToPtr(false)},
		{
			name:    "When reverse is off its other settings are not checked",
			reverse: periodicPackageModeTemplateMigrationReverseConfig{Target: "sideways"},
		},
		{
			name:    "When reverse names a known target and an operation it should pass",
			reverse: periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, Target: "literal", OperationID: "op-1"},
		},
		{
			name:    "When reverse names the predicate target it should pass",
			reverse: periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, Target: "predicate", OperationID: "op-1"},
		},
		{
			name:          "When reverse names no target it should fail",
			reverse:       periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, OperationID: "op-1"},
			wantErrorText: "periodic.tasks.packageModeTemplateMigration.reverse.target must be one of",
		},
		{
			name:          "When reverse names an unknown target it should fail",
			reverse:       periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, Target: "sideways", OperationID: "op-1"},
			wantErrorText: "periodic.tasks.packageModeTemplateMigration.reverse.target must be one of",
		},
		{
			name:          "When reverse names no operation it should fail",
			reverse:       periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, Target: "literal"},
			wantErrorText: "periodic.tasks.packageModeTemplateMigration.reverse.operationId is required",
		},
		{
			name:          "When the reverse operation is blank it should fail",
			reverse:       periodicPackageModeTemplateMigrationReverseConfig{Enabled: true, Target: "literal", OperationID: "   "},
			wantErrorText: "periodic.tasks.packageModeTemplateMigration.reverse.operationId is required",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Periodic: &periodicConfig{Tasks: periodicTasksConfig{
				PackageModeTemplateMigration: periodicPackageModeTemplateMigrationTaskConfig{
					Enabled: tc.enabled,
					Reverse: tc.reverse,
				},
			}}}

			err := Validate(cfg)
			if tc.wantErrorText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErrorText)
		})
	}
}
