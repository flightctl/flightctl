package config

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
)

const (
	// DefaultReportInterval is the report cadence used when none is configured
	// or negotiated.
	DefaultReportInterval = 5 * time.Minute
	// MinReportInterval is the shortest cadence a parent accepts.
	MinReportInterval = time.Minute
	// MaxReportInterval is the longest cadence a parent accepts.
	MaxReportInterval = time.Hour
)

type InstanceReportingConfig struct {
	Enabled              bool             `json:"enabled,omitempty"`
	ParentURL            string           `json:"parentUrl,omitempty"`
	CABundle             string           `json:"caBundle,omitempty"`
	BootstrapCertificate string           `json:"bootstrapCertificate,omitempty"`
	BootstrapKey         api.SecureString `json:"bootstrapKey,omitempty"`
	ReportInterval       util.Duration    `json:"reportInterval,omitempty"`
	DisplayName          string           `json:"displayName,omitempty"`

	reportIntervalErr error
}

type instanceReportingConfigJSON struct {
	Enabled              bool             `json:"enabled"`
	ParentURL            string           `json:"parentUrl"`
	CABundle             string           `json:"caBundle"`
	BootstrapCertificate string           `json:"bootstrapCertificate"`
	BootstrapKey         api.SecureString `json:"bootstrapKey"`
	ReportInterval       json.RawMessage  `json:"reportInterval"`
	DisplayName          string           `json:"displayName"`
}

func (c *InstanceReportingConfig) UnmarshalJSON(data []byte) error {
	var raw instanceReportingConfigJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.Enabled = raw.Enabled
	c.ParentURL = raw.ParentURL
	c.CABundle = raw.CABundle
	c.BootstrapCertificate = raw.BootstrapCertificate
	c.BootstrapKey = raw.BootstrapKey
	c.DisplayName = raw.DisplayName
	if len(raw.ReportInterval) == 0 || string(raw.ReportInterval) == "null" {
		return nil
	}
	var interval util.Duration
	if err := json.Unmarshal(raw.ReportInterval, &interval); err != nil {
		c.ReportInterval = 0
		c.reportIntervalErr = err
		// Keep the rest of the service configuration loadable. The reporter
		// surfaces this error through InstanceReportingConfig.Validate and
		// disables reporting while local operation continues.
		return nil
	}
	c.ReportInterval = interval
	c.reportIntervalErr = nil
	return nil
}

func (c *InstanceReportingConfig) Validate() error {
	if c == nil || !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.ParentURL) == "" {
		return fmt.Errorf("parentUrl is required")
	}
	parsed, err := url.Parse(c.ParentURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("parentUrl must be a valid https URL")
	}
	if strings.TrimSpace(c.CABundle) == "" {
		return fmt.Errorf("caBundle is required")
	}
	if c.reportIntervalErr != nil {
		return fmt.Errorf("invalid reportInterval: %w", c.reportIntervalErr)
	}
	if c.ReportInterval <= 0 {
		return fmt.Errorf("reportInterval must be greater than 0")
	}
	if c.ReportInterval < util.Duration(MinReportInterval) || c.ReportInterval > util.Duration(MaxReportInterval) {
		return fmt.Errorf("reportInterval must be between %d and %d seconds", int(MinReportInterval.Seconds()), int(MaxReportInterval.Seconds()))
	}
	if (strings.TrimSpace(c.BootstrapCertificate) == "") != (strings.TrimSpace(c.BootstrapKey.Value()) == "") {
		return fmt.Errorf("bootstrapCertificate and bootstrapKey must be set together")
	}
	return nil
}

func (c *InstanceReportingConfig) LoadCABundle() ([]byte, error) {
	data, err := loadFileOrPEM(c.CABundle)
	if err != nil {
		return nil, fmt.Errorf("load CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("load CA bundle: no valid certificates found")
	}
	return data, nil
}

func (c *InstanceReportingConfig) LoadBootstrapCertificate() (tls.Certificate, error) {
	certPEM, err := loadFileOrPEM(c.BootstrapCertificate)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load bootstrap certificate: %w", err)
	}
	keyPEM, err := loadSecretFileOrPEM(c.BootstrapKey.Value())
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load bootstrap key: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load bootstrap certificate: %w", err)
	}
	return cert, nil
}

func loadFileOrPEM(value string) ([]byte, error) {
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("value is empty")
	}
	if isInlinePEM(value) {
		return []byte(value), nil
	}
	data, err := os.ReadFile(value)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func loadSecretFileOrPEM(value string) ([]byte, error) {
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("value is empty")
	}
	if isInlinePEM(value) {
		return []byte(value), nil
	}
	data, err := os.ReadFile(value)
	if err != nil {
		return nil, fmt.Errorf("unable to read key file")
	}
	return data, nil
}

func isInlinePEM(value string) bool {
	return strings.Contains(value, "-----BEGIN") || strings.Contains(value, "\n")
}
