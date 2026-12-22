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

const secretTimeout = 5 * time.Second

// ResolveStartup reads one validated source and returns usable credentials keyed
// by their exact registry. An unavailable credential does not block the others.
func ResolveStartup(ctx context.Context, seed config.RegistrySeedConfig, newK8SClient func() (k8sclient.K8SClient, error), log logrus.FieldLogger) map[string]v1beta1.DockerAuth {
	if !seed.Enabled {
		return nil
	}
	registries, err := seed.RegistriesToSeed()
	if err != nil {
		log.Warnf("Installation registry credential unavailable: %s", err)
		return nil
	}
	data, err := readSource(ctx, seed.Source, newK8SClient)
	if err != nil {
		log.Warnf("Installation registry credential unavailable: %s", err)
		return nil
	}
	var document struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		log.Warn("Installation registry credential unavailable: invalid Docker auth document")
		return nil
	}
	var credentials map[string]v1beta1.DockerAuth
	for _, registry := range registries {
		credential, ok := extractCredential(document.Auths[registry])
		if !ok {
			log.Warnf("Installation registry credential unavailable: no usable credential for %s", registry)
			continue
		}
		if credentials == nil {
			credentials = make(map[string]v1beta1.DockerAuth, len(registries))
		}
		credentials[registry] = credential
	}
	return credentials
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

func extractCredential(data json.RawMessage) (v1beta1.DockerAuth, bool) {
	var entry struct {
		Auth     string `json:"auth"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return v1beta1.DockerAuth{}, false
	}
	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
		if err != nil {
			return v1beta1.DockerAuth{}, false
		}
		var ok bool
		entry.Username, entry.Password, ok = strings.Cut(string(decoded), ":")
		if !ok {
			return v1beta1.DockerAuth{}, false
		}
	}
	if entry.Username == "" || entry.Password == "" {
		return v1beta1.DockerAuth{}, false
	}
	return v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: entry.Username, Password: entry.Password}, true
}
