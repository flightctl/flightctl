package registryconfig_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	rc "github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestEndpointFingerprints(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC)
	withRevision := func(c rc.Candidate, at time.Time, generation int64) rc.Candidate {
		c.Repository.Metadata.CreationTimestamp = &at
		c.Repository.Metadata.Generation = &generation
		return c
	}
	repo := func(name, host string, enabled bool) rc.Candidate {
		return withRevision(candidate(t, name, domain.OciRepoSpec{Registry: host, DevicePullAccess: &enabled}), created, 1)
	}
	fingerprints := func(candidates ...rc.Candidate) rc.EndpointFingerprintSet {
		t.Helper()
		set, err := rc.EndpointFingerprints(orgID, candidates)
		require.NoError(t, err)
		return set
	}
	const endpoint, otherEndpoint = "docker.io", "registry.example:5000"
	a := repo("a", "registry-1.docker.io", true)
	b := repo("b", "index.docker.io", false)
	other := repo("other", otherEndpoint, true)
	baseline := fingerprints(a, b, other)
	empty := fingerprints().ForEndpoint(endpoint)

	foreign := repo("foreign", endpoint, true)
	foreign.OrganizationID = uuid.New()
	var gitRepo domain.Repository
	require.NoError(t, gitRepo.Spec.FromGitRepoSpec(domain.GitRepoSpec{}))
	git := rc.Candidate{OrganizationID: orgID, Repository: gitRepo}
	metadata := a
	metadata.Repository.Metadata.Labels = lo.ToPtr(map[string]string{"test": "updated"})
	metadata.Repository.Metadata.Annotations = lo.ToPtr(map[string]string{"test": "updated"})
	metadata.Repository.Metadata.ResourceVersion = lo.ToPtr("5")
	metadata.Repository.Status = &domain.RepositoryStatus{}

	for _, tt := range []struct {
		name       string
		candidates []rc.Candidate
		same       bool
	}{
		{"When list order and Docker Hub aliases change it should keep the fingerprint", []rc.Candidate{other, b, repo("a", "Docker.io", true)}, true},
		{"When only a timestamp's zone changes it should keep the fingerprint", []rc.Candidate{withRevision(a, created.In(time.FixedZone("offset", 3600)), 1), b, other}, true},
		{"When metadata and status change it should keep the fingerprint", []rc.Candidate{metadata, b, other}, true},
		{"When unrelated candidates change it should keep the fingerprint", []rc.Candidate{a, b, withRevision(other, created, 2), foreign, git}, true},
		{"When credential bytes differ at the same revision it should keep the fingerprint", []rc.Candidate{withRevision(credential(t, "a", endpoint, ""), created, 1), b, other}, true},
		{"When a Repository appears it should change the fingerprint", []rc.Candidate{a, b, other, repo("new", endpoint, true)}, false},
		{"When a disabled Repository disappears it should change the fingerprint", []rc.Candidate{a, other}, false},
		{"When a Repository is recreated under the same name it should change the fingerprint", []rc.Candidate{withRevision(a, created.Add(time.Nanosecond), 1), b, other}, false},
		{"When a Repository generation advances it should change the fingerprint", []rc.Candidate{withRevision(a, created, 2), b, other}, false},
		{"When a Repository moves away it should change the fingerprint", []rc.Candidate{repo("a", otherEndpoint, true), b, other}, false},
		{"When a Repository moves in it should change the fingerprint", []rc.Candidate{a, b, repo("other", endpoint, true)}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := fingerprints(tt.candidates...).ForEndpoint(endpoint)
			if tt.same {
				require.Equal(t, baseline.ForEndpoint(endpoint), got)
			} else {
				require.NotEqual(t, baseline.ForEndpoint(endpoint), got)
			}
		})
	}
	require.NotEmpty(t, empty)
	require.Equal(t, empty, fingerprints(foreign, git).ForEndpoint(endpoint))
	require.NotEqual(t, empty, baseline.ForEndpoint(endpoint))
	require.Equal(t, empty, baseline.ForEndpoint("registry.example"))
	require.NotEqual(t, empty, baseline.ForEndpoint(otherEndpoint))

	t.Run("When an endpoint is invalid it should return a sanitized error", func(t *testing.T) {
		_, err := rc.EndpointFingerprints(orgID, []rc.Candidate{repo("invalid", "sensitive/path", true)})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sensitive")
	})
}

func TestEndpointFingerprintsRejectInvalidCandidates(t *testing.T) {
	const endpoint = "quay.io"
	valid := candidate(t, "valid", domain.OciRepoSpec{Registry: endpoint})
	empty := rc.EndpointFingerprintSet{}.ForEndpoint(endpoint)
	for _, tc := range []struct {
		name     string
		repoName string
		spec     string
		wantErr  string
	}{
		{"When the Repository type is malformed it should reject the snapshot", "bad", `{"type":42}`, "invalid Repository type"},
		{"When the Repository type is unknown it should reject the snapshot", "bad", `{"type":"unsupported"}`, "invalid Repository type"},
		{"When an OCI Repository is unnamed it should reject the snapshot", "", `{"type":"oci","registry":"quay.io"}`, "missing Repository name"},
		{"When an OCI Repository spec is malformed it should reject the snapshot", "bad", `{"type":"oci","registry":42}`, `invalid OCI Repository "bad"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spec domain.RepositorySpec
			require.NoError(t, json.Unmarshal([]byte(tc.spec), &spec))
			bad := rc.Candidate{OrganizationID: orgID, Repository: domain.Repository{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(tc.repoName)},
				Spec:     spec,
			}}
			fingerprints, err := rc.EndpointFingerprints(orgID, []rc.Candidate{valid, bad})
			require.ErrorContains(t, err, tc.wantErr)
			require.Equal(t, empty, fingerprints.ForEndpoint(endpoint))
		})
	}
}
