package k8s

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEnsureUpdaterCatalogConfigMap(t *testing.T) {
	const (
		namespace = "catalog-e2e"
		name      = "firmware-updaters-r1"
		catalog   = "apiVersion: firmware-catalog/v1\nrevision: 1\nreleases: []\n"
	)
	readOnly := true
	tests := []struct {
		name      string
		existing  *corev1.ConfigMap
		wantError bool
	}{
		{name: "When the ConfigMap is absent it should create an immutable revision"},
		{
			name: "When the immutable ConfigMap matches it should reuse the revision",
			existing: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Immutable:  &readOnly,
				Data:       map[string]string{updaterCatalogKey: catalog},
			},
		},
		{
			name: "When the ConfigMap is mutable it should reject the revision",
			existing: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Data:       map[string]string{updaterCatalogKey: catalog},
			},
			wantError: true,
		},
		{
			name: "When the ConfigMap content differs it should reject the revision",
			existing: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Immutable:  &readOnly,
				Data:       map[string]string{updaterCatalogKey: "other catalog"},
			},
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset()
			maps := client.CoreV1().ConfigMaps(namespace)
			if tt.existing != nil {
				_, err := maps.Create(t.Context(), tt.existing, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			activator := updaterCatalogActivator{infra: &InfraProvider{client: client}}
			err := activator.ensureConfigMap(t.Context(), namespace, name, catalog)
			if tt.wantError {
				require.Error(t, err)
				got, err := maps.Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, tt.existing.Data, got.Data)
				require.Equal(t, tt.existing.Immutable, got.Immutable)
				return
			}
			require.NoError(t, err)
			got, err := maps.Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, &readOnly, got.Immutable)
			require.Equal(t, catalog, got.Data[updaterCatalogKey])
		})
	}
}
