package firmwaretransport

import (
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/stretchr/testify/require"
)

func TestSelectedBindingUsesTheAdmittedResources(t *testing.T) {
	t.Skip("firmware updates are not supported in 1.5")
	descriptor := firmwarepolicy.Hash([]byte("descriptor"))
	for _, tc := range []struct {
		name     string
		repos    []string
		stale    bool
		revoked  bool
		wantRepo string
	}{
		{name: "When the updater selects one source it should receive only that source", repos: []string{"payload"}, wantRepo: "payload"},
		{name: "When the source is missing it should hold the download", repos: []string{"ungranted"}},
		{name: "When the source has been withdrawn it should hold the download", repos: []string{"payload"}, revoked: true},
		{name: "When the target changes it should reject the old resources", repos: []string{"payload"}, stale: true},
		{name: "When the selection repeats a source it should reject the selection", repos: []string{"payload", "payload"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &api.FirmwareSpec{}
			resources, err := ConfigResources(Binding{APIVersion: Version, Sources: []Source{
				{Repository: "payload", URL: "https://payload.example/capsules", Auth: &Auth{Token: "payload-canary"}},
				{Repository: "unused", URL: "https://unused.example/capsules", Auth: &Auth{Token: "unused-canary"}},
			}}, target, descriptor)
			require.NoError(t, err)
			require.Empty(t, api.ValidateConfigResources(resources))
			if tc.revoked {
				resources = resources[1:]
			}
			if tc.stale {
				retry := int64(1)
				target.RetryGeneration = &retry
			}
			binding, err := SelectedBinding(&api.Device{Spec: &api.DeviceSpec{Firmware: target, ConfigResources: &resources}}, tc.repos, descriptor)
			if tc.wantRepo != "" {
				require.NoError(t, err)
				require.Len(t, binding.Sources, 1)
				require.Equal(t, tc.wantRepo, binding.Sources[0].Repository)
				require.Equal(t, "payload-canary", binding.Sources[0].Auth.Token)
			} else {
				require.Error(t, err)
				require.Empty(t, binding.Sources)
			}
		})
	}
}
