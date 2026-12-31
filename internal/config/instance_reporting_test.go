package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/stretchr/testify/require"
)

func TestNewDefaultInstanceReporting(t *testing.T) {
	cfg := NewDefault()
	require.NotNil(t, cfg.InstanceReporting)
	require.False(t, cfg.InstanceReporting.Enabled)
	require.Equal(t, 5*time.Minute, time.Duration(cfg.InstanceReporting.ReportInterval))
}

func TestInstanceReportingConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*InstanceReportingConfig)
		wantErr string
	}{
		{
			name: "When disabled it should ignore empty fields",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.Enabled = false
			},
		},
		{
			name:   "When enabled with valid settings it should pass",
			mutate: func(cfg *InstanceReportingConfig) {},
		},
		{
			name: "When parent URL is missing it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ParentURL = ""
			},
			wantErr: "parentUrl is required",
		},
		{
			name: "When parent URL is not https it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ParentURL = "http://parent:7445"
			},
			wantErr: "parentUrl must be a valid https URL",
		},
		{
			name: "When parent URL has no hostname it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ParentURL = "https://:7445"
			},
			wantErr: "parentUrl must be a valid https URL",
		},
		{
			name: "When parent URL contains user info it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ParentURL = "https://user:password@parent:7445"
			},
			wantErr: "parentUrl must be a valid https URL",
		},
		{
			name: "When parent URL contains a query it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ParentURL = "https://parent:7445?foo=bar"
			},
			wantErr: "parentUrl must be a valid https URL",
		},
		{
			name: "When CA bundle is missing it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.CABundle = ""
			},
			wantErr: "caBundle is required",
		},
		{
			name: "When report interval is not positive it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ReportInterval = 0
			},
			wantErr: "reportInterval must be greater than 0",
		},
		{
			name: "When report interval is below the minimum cadence it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ReportInterval = util.Duration(59 * time.Second)
			},
			wantErr: "reportInterval must be between 60 and 3600 seconds",
		},
		{
			name: "When report interval is above the maximum cadence it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ReportInterval = util.Duration(3601 * time.Second)
			},
			wantErr: "reportInterval must be between 60 and 3600 seconds",
		},
		{
			name: "When report interval is the minimum cadence it should pass",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ReportInterval = util.Duration(MinReportInterval)
			},
		},
		{
			name: "When report interval is the maximum cadence it should pass",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.ReportInterval = util.Duration(MaxReportInterval)
			},
		},
		{
			name: "When only the bootstrap certificate is set it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.BootstrapKey = ""
			},
			wantErr: "bootstrapCertificate and bootstrapKey must be set together",
		},
		{
			name: "When only the bootstrap key is set it should fail",
			mutate: func(cfg *InstanceReportingConfig) {
				cfg.BootstrapCertificate = ""
			},
			wantErr: "bootstrapCertificate and bootstrapKey must be set together",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &InstanceReportingConfig{
				Enabled:              true,
				ParentURL:            "https://parent:7445",
				CABundle:             "ca-bundle",
				BootstrapCertificate: "bootstrap-cert",
				BootstrapKey:         "bootstrap-key",
				ReportInterval:       util.Duration(5 * time.Minute),
			}
			tc.mutate(cfg)
			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidateDoesNotFailForInvalidInstanceReporting(t *testing.T) {
	cfg := NewDefault()
	cfg.InstanceReporting = &InstanceReportingConfig{Enabled: true}
	// The reporter validates its own configuration and disables reporting
	// without failing the rest of the service.
	require.NoError(t, Validate(cfg))
	require.Error(t, cfg.InstanceReporting.Validate())
}

func TestLoadWithMalformedInstanceReportingInterval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	contents := []byte("instanceReporting:\n  enabled: true\n  parentUrl: https://parent:7445\n  caBundle: ca\n  reportInterval: abc\n")
	require.NoError(t, os.WriteFile(path, contents, 0600))

	cfg, err := Load(path)
	require.NoError(t, err)
	require.NotNil(t, cfg.InstanceReporting)
	require.Error(t, cfg.InstanceReporting.reportIntervalErr)
	require.ErrorContains(t, cfg.InstanceReporting.Validate(), "reportInterval")
}

func TestInstanceReportingConfigLoadCABundle(t *testing.T) {
	dir := t.TempDir()
	initTmpCerts(t, dir, "instance")
	certPath := filepath.Join(dir, "instance.crt")
	certPEM, err := os.ReadFile(certPath)
	require.NoError(t, err)

	t.Run("When the value is a file path it should load the bundle", func(t *testing.T) {
		cfg := &InstanceReportingConfig{CABundle: certPath}
		bundle, err := cfg.LoadCABundle()
		require.NoError(t, err)
		require.NotEmpty(t, bundle)
	})

	t.Run("When the value is inline PEM it should load the bundle", func(t *testing.T) {
		cfg := &InstanceReportingConfig{CABundle: string(certPEM)}
		bundle, err := cfg.LoadCABundle()
		require.NoError(t, err)
		require.NotEmpty(t, bundle)
	})

	t.Run("When inline PEM has leading text it should load the bundle", func(t *testing.T) {
		cfg := &InstanceReportingConfig{CABundle: "Bag Attributes\n" + string(certPEM)}
		bundle, err := cfg.LoadCABundle()
		require.NoError(t, err)
		require.NotEmpty(t, bundle)
	})

	t.Run("When the file is missing it should fail", func(t *testing.T) {
		cfg := &InstanceReportingConfig{CABundle: filepath.Join(dir, "missing.crt")}
		_, err := cfg.LoadCABundle()
		require.Error(t, err)
	})

	t.Run("When the PEM is invalid it should fail", func(t *testing.T) {
		cfg := &InstanceReportingConfig{CABundle: "-----BEGIN CERTIFICATE-----\ninvalid\n-----END CERTIFICATE-----"}
		_, err := cfg.LoadCABundle()
		require.Error(t, err)
	})
}

func TestInstanceReportingConfigLoadBootstrapCertificate(t *testing.T) {
	dir := t.TempDir()
	initTmpCerts(t, dir, "instance")
	certPath := filepath.Join(dir, "instance.crt")
	keyPath := filepath.Join(dir, "instance.key")
	certPEM, err := os.ReadFile(certPath)
	require.NoError(t, err)
	keyPEM, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	t.Run("When the values are file paths it should load the pair", func(t *testing.T) {
		cfg := &InstanceReportingConfig{
			BootstrapCertificate: certPath,
			BootstrapKey:         api.SecureString(keyPath),
		}
		cert, err := cfg.LoadBootstrapCertificate()
		require.NoError(t, err)
		require.NotEmpty(t, cert.Certificate)
	})

	t.Run("When the values are inline PEM it should load the pair", func(t *testing.T) {
		cfg := &InstanceReportingConfig{
			BootstrapCertificate: string(certPEM),
			BootstrapKey:         api.SecureString(string(keyPEM)),
		}
		cert, err := cfg.LoadBootstrapCertificate()
		require.NoError(t, err)
		require.NotEmpty(t, cert.Certificate)
	})

	t.Run("When the key has leading text it should load the pair", func(t *testing.T) {
		cfg := &InstanceReportingConfig{
			BootstrapCertificate: certPath,
			BootstrapKey:         api.SecureString("Bag Attributes\n" + string(keyPEM)),
		}
		cert, err := cfg.LoadBootstrapCertificate()
		require.NoError(t, err)
		require.NotEmpty(t, cert.Certificate)
	})

	t.Run("When an inline key is invalid it should not leak key material", func(t *testing.T) {
		const keyMaterial = "Bag Attributes\nnot a key"
		cfg := &InstanceReportingConfig{
			BootstrapCertificate: certPath,
			BootstrapKey:         api.SecureString(keyMaterial),
		}
		_, err := cfg.LoadBootstrapCertificate()
		require.Error(t, err)
		require.False(t, strings.Contains(err.Error(), "not a key"))
	})

	t.Run("When the key is missing it should fail", func(t *testing.T) {
		cfg := &InstanceReportingConfig{BootstrapCertificate: certPath}
		_, err := cfg.LoadBootstrapCertificate()
		require.Error(t, err)
	})
}

func TestConfig_String_RedactsInstanceReportingSecrets(t *testing.T) {
	const bootstrapKey = "instance-bootstrap-key-secret"
	const bootstrapCertificate = "-----BEGIN CERTIFICATE-----\nbootstrap-certificate-secret\n-----END CERTIFICATE-----"
	const caBundle = "-----BEGIN CERTIFICATE-----\nca-bundle-secret\n-----END CERTIFICATE-----"
	cfg := &Config{
		InstanceReporting: &InstanceReportingConfig{
			CABundle:             caBundle,
			BootstrapCertificate: bootstrapCertificate,
			BootstrapKey:         api.SecureString(bootstrapKey),
		},
	}

	result := cfg.String()
	require.NotContains(t, result, bootstrapKey)
	require.NotContains(t, result, bootstrapCertificate)
	require.NotContains(t, result, caBundle)

	var decoded struct {
		InstanceReporting struct {
			CABundle             string `json:"caBundle"`
			BootstrapCertificate string `json:"bootstrapCertificate"`
			BootstrapKey         string `json:"bootstrapKey"`
		} `json:"instanceReporting"`
	}
	require.NoError(t, json.Unmarshal([]byte(result), &decoded))
	require.Equal(t, "[REDACTED]", decoded.InstanceReporting.CABundle)
	require.Equal(t, "[REDACTED]", decoded.InstanceReporting.BootstrapCertificate)
	require.Equal(t, "[REDACTED]", decoded.InstanceReporting.BootstrapKey)

	require.Equal(t, caBundle, cfg.InstanceReporting.CABundle)
	require.Equal(t, bootstrapCertificate, cfg.InstanceReporting.BootstrapCertificate)
	require.Equal(t, bootstrapKey, cfg.InstanceReporting.BootstrapKey.Value())
}
