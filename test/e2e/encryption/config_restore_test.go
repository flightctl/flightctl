package encryption_test

import (
	"errors"
	"fmt"
	"maps"
	"testing"

	internalconfig "github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// Only configuration methods are implemented; other infra operations must not be
// needed to restore an encryption snapshot.
type encryptionConfigRecorder struct {
	infra.InfraProvider
	configs     map[infra.ServiceName]string
	writes      []infra.ServiceName
	failService infra.ServiceName
	writeErr    error
}

func (p *encryptionConfigRecorder) SetServiceConfig(service infra.ServiceName, _ string, content string) error {
	p.writes = append(p.writes, service)
	if service == p.failService {
		return p.writeErr
	}
	p.configs[service] = content
	return nil
}

func (p *encryptionConfigRecorder) SetEncryptionConfig(service infra.ServiceName, enc *internalconfig.EncryptionConfig) error {
	updated, err := infra.MarshalEncryptionConfigIntoYAML(p.configs[service], enc)
	if err != nil {
		return err
	}
	return p.SetServiceConfig(service, "config.yaml", updated)
}

func TestRestoreEncryptionConfigOnAllServices(t *testing.T) {
	tests := []struct {
		name     string
		snapshot string
	}{
		{
			name: "When the snapshot has encryption it should restore only that section on each service",
			snapshot: `service:
  baseUrl: https://api.example.test
metrics:
  apiCollector:
    enabled: true
encryption:
  activeKeyID: original
  keys:
  - id: original
    path: /keys/original
  - id: previous
    path: /keys/previous
`,
		},
		{
			name:     "When the snapshot omits encryption it should restore the implicit default without copying API settings",
			snapshot: "service:\n  baseUrl: https://api.example.test\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configs := map[infra.ServiceName]string{
				infra.ServiceAPI:      "service:\n  baseUrl: https://api.example.test\nauth:\n  type: k8s\n",
				infra.ServiceWorker:   "service: {}\nworker:\n  vmRender:\n    passtWorkarounds: true\nmetrics:\n  workerCollector:\n    enabled: true\nca:\n  internalConfig:\n    certStore: /worker/certs\n",
				infra.ServicePeriodic: "service: {}\nperiodic:\n  releaseNamespace: test-namespace\n  consumers: 3\n",
			}
			for service, config := range configs {
				configs[service] = config + "kv:\n  hostname: redis.example.test\nencryption:\n  activeKeyID: rotated\n  keys:\n  - id: rotated\n    path: /keys/rotated\n"
			}
			before := maps.Clone(configs)
			recorder := &encryptionConfigRecorder{configs: configs}
			providers := &infra.Providers{Infra: recorder}

			require.NoError(t, restoreEncryptionConfigOnAllServices(providers, tt.snapshot))
			require.Equal(t, []infra.ServiceName{infra.ServiceAPI, infra.ServiceWorker, infra.ServicePeriodic}, recorder.writes)
			wantEncryption, err := infra.ParseEncryptionConfig(tt.snapshot)
			require.NoError(t, err)
			for service, original := range before {
				var want, got map[string]interface{}
				require.NoError(t, yaml.Unmarshal([]byte(original), &want))
				require.NoError(t, yaml.Unmarshal([]byte(recorder.configs[service]), &got))
				delete(want, "encryption")
				delete(got, "encryption")
				require.Equal(t, want, got, "%s must retain all non-encryption settings", service)
				gotEncryption, err := infra.ParseEncryptionConfig(recorder.configs[service])
				require.NoError(t, err)
				require.Equal(t, wantEncryption, gotEncryption, "%s must restore the saved key ring", service)
			}
		})
	}
}

func TestRestoreEncryptionConfigOnAllServicesErrors(t *testing.T) {
	t.Run("When providers are missing it should fail without panicking", func(t *testing.T) {
		for _, providers := range []*infra.Providers{nil, {}} {
			err := restoreEncryptionConfigOnAllServices(providers, "encryption: {}\n")
			require.ErrorContains(t, err, "providers not initialized")
		}
	})

	for _, snapshot := range []string{"encryption: [", "encryption: not-a-key-ring"} {
		t.Run(fmt.Sprintf("When the snapshot is invalid it should fail before writing %q", snapshot), func(t *testing.T) {
			recorder := &encryptionConfigRecorder{configs: make(map[infra.ServiceName]string)}
			err := restoreEncryptionConfigOnAllServices(&infra.Providers{Infra: recorder}, snapshot)
			require.Error(t, err)
			require.Empty(t, recorder.writes)
		})
	}

	for _, service := range []infra.ServiceName{infra.ServiceAPI, infra.ServiceWorker, infra.ServicePeriodic} {
		t.Run(fmt.Sprintf("When restoring %s fails it should return the cause and stop", service), func(t *testing.T) {
			writeErr := errors.New("configuration update failed")
			recorder := &encryptionConfigRecorder{
				configs:     make(map[infra.ServiceName]string),
				failService: service,
				writeErr:    writeErr,
			}
			err := restoreEncryptionConfigOnAllServices(&infra.Providers{Infra: recorder}, "service: {}\n")
			require.ErrorIs(t, err, writeErr)
			require.ErrorContains(t, err, string(service))
			require.Equal(t, service, recorder.writes[len(recorder.writes)-1])
		})
	}

	t.Run("When the saved snapshot is empty it should reject it", func(t *testing.T) {
		require.ErrorContains(t, restoreEncryptionConfig(""), "savedConfig is empty")
	})
}
