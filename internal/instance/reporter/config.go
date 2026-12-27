package reporter

import (
	"crypto/tls"
	"fmt"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/poll"
)

const (
	defaultApprovalPollBase = 5 * time.Second
	maxApprovalPollDelay    = time.Minute
	defaultReportPollBase   = time.Second
	defaultReportInterval   = 5 * time.Minute
)

type Config struct {
	Enabled              bool
	ParentURL            string
	CABundle             []byte
	BootstrapCertificate tls.Certificate
	ReportInterval       time.Duration
	DisplayName          string
	ApprovalPoll         poll.Config
	ReportPoll           poll.Config
	// Source is the raw configuration used to reload file-based credentials.
	Source *config.InstanceReportingConfig
}

func LoadConfig(cfg config.InstanceReportingConfig) (Config, error) {
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	result := Config{
		Enabled:        cfg.Enabled,
		ParentURL:      cfg.ParentURL,
		ReportInterval: time.Duration(cfg.ReportInterval),
		DisplayName:    cfg.DisplayName,
		Source:         &cfg,
	}
	if !cfg.Enabled {
		return result, nil
	}

	result.ApprovalPoll = defaultApprovalPollConfig()
	result.ReportPoll = defaultReportPollConfig(result.ReportInterval)

	caBundle, err := cfg.LoadCABundle()
	if err != nil {
		return result, err
	}
	result.CABundle = caBundle

	if strings.TrimSpace(cfg.BootstrapCertificate) != "" || strings.TrimSpace(cfg.BootstrapKey.Value()) != "" {
		cert, err := cfg.LoadBootstrapCertificate()
		if err != nil {
			return result, err
		}
		result.BootstrapCertificate = cert
	}

	return result, nil
}

// LoadCABundle loads a CA bundle from a file path or inline PEM.
func LoadCABundle(value string) ([]byte, error) {
	cfg := config.InstanceReportingConfig{CABundle: value}
	return cfg.LoadCABundle()
}

// LoadBootstrapCertificate loads a bootstrap certificate and key from file paths or inline PEM.
func LoadBootstrapCertificate(certValue, keyValue string) (tls.Certificate, error) {
	cfg := config.InstanceReportingConfig{
		BootstrapCertificate: certValue,
		BootstrapKey:         api.SecureString(keyValue),
	}
	return cfg.LoadBootstrapCertificate()
}

func defaultApprovalPollConfig() poll.Config {
	return poll.Config{
		BaseDelay:    defaultApprovalPollBase,
		Factor:       2,
		MaxDelay:     maxApprovalPollDelay,
		JitterFactor: 0.1,
	}
}

func defaultReportPollConfig(reportInterval time.Duration) poll.Config {
	if reportInterval <= 0 {
		reportInterval = defaultReportInterval
	}
	baseDelay := defaultReportPollBase
	if reportInterval < baseDelay {
		baseDelay = reportInterval
	}
	return poll.Config{
		BaseDelay:    baseDelay,
		Factor:       2,
		MaxDelay:     reportInterval,
		JitterFactor: 0.1,
	}
}

func validatePollConfig(name string, cfg *poll.Config) error {
	if cfg.BaseDelay == 0 {
		return fmt.Errorf("%s poll base delay must be set", name)
	}
	return cfg.Validate()
}
