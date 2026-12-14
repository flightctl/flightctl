package firmware

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestResolveFirmwareTransportRequiresGrantsForEveryCandidate(t *testing.T) {
	org := uuid.New()
	for _, test := range []struct {
		name      string
		network   []string
		creds     []string
		mutate    func(*domain.Repository)
		wantError string
	}{
		{name: "When an unused candidate lacks network access it should hold the entire binding",
			network: []string{"firmware-artifacts"}, creds: []string{"firmware-artifacts"}, wantError: "network grant"},
		{name: "When an authenticated candidate lacks credential access it should hold the entire binding",
			network: testRepositoryRefs, creds: []string{"firmware-artifacts"}, wantError: "credential grant"},
		{name: "When a source opts out of TLS verification it should reject it",
			network: testRepositoryRefs, creds: testRepositoryRefs, wantError: "server verification",
			mutate: func(repo *domain.Repository) {
				spec, err := repo.Spec.AsHttpRepoSpec()
				require.NoError(t, err)
				disable := true
				spec.HttpConfig.SkipServerVerification = &disable
				require.NoError(t, repo.Spec.FromHttpRepoSpec(spec))
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFirmwareRepositoryStore(t, org, testRepositoryRefs...)
			if test.mutate != nil {
				test.mutate(store.repositories[org]["firmware-signatures"])
			}
			approved := newTestDescriptor()
			approved.PrepareAccess = &firmwarepolicy.AccessGrant{NetworkRepositories: test.network, CredentialRepositories: test.creds}
			provider := newStubProvider(approved)
			snapshot, err := ResolveFirmwareTransport(t.Context(), org, provider, store, newTestFirmware(t))
			require.ErrorContains(t, err, test.wantError)
			require.NotContains(t, err.Error(), testRepositoryCredential)
			require.Nil(t, snapshot)
		})
	}
}

func TestResolveFirmwareTransportRejectsMissingRepositoryService(t *testing.T) {
	org := uuid.New()
	snapshot, err := ResolveFirmwareTransport(t.Context(), org, newStubProvider(newTestDescriptor()), nil, newTestFirmware(t))
	require.ErrorIs(t, err, ErrFirmwareTransportNotConfigured)
	require.Nil(t, snapshot)
}

func TestResolveFirmwareTransportSkipsLookupWithoutFirmwareTarget(t *testing.T) {
	org := uuid.New()
	snapshot, err := ResolveFirmwareTransport(t.Context(), org, newStubProvider(newTestDescriptor()), nil, nil)
	require.NoError(t, err)
	require.Nil(t, snapshot)
}
