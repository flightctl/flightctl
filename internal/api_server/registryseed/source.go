package registryseed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/sirupsen/logrus"
)

const (
	registry      = "registry.redhat.io"
	secretTimeout = 5 * time.Second
)

// ResolveStartup reads a validated startup source. It returns nil on disabled
// acquisition or after warning about an unavailable credential.
func ResolveStartup(ctx context.Context, seed config.RegistrySeedConfig, newK8SClient func() (k8sclient.K8SClient, error), log logrus.FieldLogger) *v1beta1.DockerAuth {
	if !seed.Enabled {
		return nil
	}
	data, err := readSource(ctx, seed.Source, newK8SClient)
	if err != nil {
		log.Warnf("Installation registry credential unavailable: %s", err)
		return nil
	}
	credential := extractCredential(data)
	if credential == nil {
		log.Warn("Installation registry credential unavailable: no usable registry.redhat.io credential in source")
	}
	return credential
}

// Source errors describe the failure without propagating filesystem or API error text.
func readSource(ctx context.Context, source config.RegistrySeedSource, newK8SClient func() (k8sclient.K8SClient, error)) ([]byte, error) {
	if ref := source.SecretRef; ref != nil {
		client, err := newK8SClient()
		if err != nil {
			return nil, errors.New("cannot initialize the Kubernetes client")
		}
		ctx, cancel := context.WithTimeout(ctx, secretTimeout)
		defer cancel()
		secret, err := client.GetSecret(ctx, ref.Namespace, ref.Name)
		if err != nil {
			return nil, errors.New("cannot read the configured Secret")
		}
		data, ok := secret.Data[ref.Key]
		if !ok {
			return nil, errors.New("the configured key is absent from the Secret")
		}
		return data, nil
	}
	path := *source.AuthFile
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the configured auth file is unavailable")
	}
	data, err := os.ReadFile(path) //nolint:gosec // The path is installation administrator configuration.
	if err != nil {
		return nil, errors.New("cannot read the configured auth file")
	}
	return data, nil
}

func extractCredential(data []byte) *v1beta1.DockerAuth {
	var document struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil
	}
	var entry struct {
		Auth     string `json:"auth"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(document.Auths[registry], &entry); err != nil {
		return nil
	}
	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
		if err != nil {
			return nil
		}
		var ok bool
		entry.Username, entry.Password, ok = strings.Cut(string(decoded), ":")
		if !ok {
			return nil
		}
	}
	if entry.Username == "" || entry.Password == "" {
		return nil
	}
	return &v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: entry.Username, Password: entry.Password}
}
