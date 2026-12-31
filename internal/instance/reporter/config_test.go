package reporter

import (
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/stretchr/testify/require"
)

func TestLoadConfig(t *testing.T) {
	t.Run("When reporting is disabled it should not require parent settings", func(t *testing.T) {
		cfg, err := LoadConfig(config.InstanceReportingConfig{})
		require.NoError(t, err)
		require.False(t, cfg.Enabled)
		require.Empty(t, cfg.CABundle)
	})

	t.Run("When reporting is enabled it should load the CA and use the default polls", func(t *testing.T) {
		caPEM := newCertificatePEM(t)
		cfg, err := LoadConfig(config.InstanceReportingConfig{
			Enabled:        true,
			ParentURL:      "https://parent:7445",
			CABundle:       string(caPEM),
			ReportInterval: util.Duration(5 * time.Minute),
			DisplayName:    "child",
		})
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		require.Equal(t, caPEM, cfg.CABundle)
		require.Equal(t, 5*time.Minute, cfg.ReportInterval)
		require.Equal(t, "child", cfg.DisplayName)
		require.Equal(t, 5*time.Second, cfg.ApprovalPoll.BaseDelay)
		require.Equal(t, time.Minute, cfg.ApprovalPoll.MaxDelay)
		require.Equal(t, 5*time.Minute, cfg.ReportPoll.MaxDelay)
	})

	t.Run("When a bootstrap certificate and key are configured it should load them", func(t *testing.T) {
		caPEM := newCertificatePEM(t)
		identity, certPEM := newIdentityWithCertificate(t)
		cfg, err := LoadConfig(config.InstanceReportingConfig{
			Enabled:              true,
			ParentURL:            "https://parent:7445",
			CABundle:             string(caPEM),
			BootstrapCertificate: string(certPEM),
			BootstrapKey:         api.SecureString(identity.PrivateKey),
			ReportInterval:       util.Duration(5 * time.Minute),
		})
		require.NoError(t, err)
		require.NotEmpty(t, cfg.BootstrapCertificate.Certificate)
	})

	t.Run("When the CA bundle is invalid it should return an error", func(t *testing.T) {
		_, err := LoadConfig(config.InstanceReportingConfig{
			Enabled:        true,
			ParentURL:      "https://parent:7445",
			CABundle:       "not a certificate",
			ReportInterval: util.Duration(5 * time.Minute),
		})
		require.Error(t, err)
	})
}
