package registryconfig

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

type repositoryRevision struct {
	Name       string
	CreatedAt  time.Time
	Generation int64
}

var emptyEndpointFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("[]")))

// EndpointFingerprintSet describes Repository revisions by normalized registry endpoint.
type EndpointFingerprintSet struct {
	byEndpoint map[string]string
}

// ForEndpoint returns the empty-set fingerprint when the endpoint has no OCI Repositories.
func (s EndpointFingerprintSet) ForEndpoint(endpoint string) string {
	if fingerprint, ok := s.byEndpoint[endpoint]; ok {
		return fingerprint
	}
	return emptyEndpointFingerprint
}

// EndpointFingerprints uses the organization-scoped Repository revisions, including disabled Repositories.
func EndpointFingerprints(orgID uuid.UUID, candidates []Candidate) (EndpointFingerprintSet, error) {
	revisions := make(map[string][]repositoryRevision)
	for _, candidate := range candidates {
		if candidate.OrganizationID != orgID {
			continue
		}
		repo := candidate.Repository
		kind, err := repo.Spec.Discriminator()
		if err != nil {
			return EndpointFingerprintSet{}, &inputError{message: "invalid Repository type", cause: err}
		}
		if kind == string(domain.RepoSpecTypeGit) || kind == string(domain.RepoSpecTypeHttp) {
			continue
		}
		if kind != string(domain.RepoSpecTypeOci) {
			return EndpointFingerprintSet{}, fmt.Errorf("invalid Repository type")
		}
		name := lo.FromPtr(repo.Metadata.Name)
		if name == "" {
			return EndpointFingerprintSet{}, fmt.Errorf("missing Repository name")
		}
		spec, err := repo.Spec.AsOciRepoSpec()
		if err != nil {
			return EndpointFingerprintSet{}, &inputError{message: fmt.Sprintf("invalid OCI Repository %q", name), cause: err}
		}
		endpoint, err := normalizeRegistry(spec.Registry)
		if err != nil {
			return EndpointFingerprintSet{}, fmt.Errorf("invalid endpoint for Repository %q: %w", name, err)
		}
		revisions[endpoint] = append(revisions[endpoint], repositoryRevision{
			Name:       name,
			CreatedAt:  lo.FromPtr(repo.Metadata.CreationTimestamp).UTC(),
			Generation: lo.FromPtr(repo.Metadata.Generation),
		})
	}

	set := EndpointFingerprintSet{byEndpoint: make(map[string]string, len(revisions))}
	for endpoint, entries := range revisions {
		slices.SortFunc(entries, func(a, b repositoryRevision) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Generation, b.Generation))
		})
		payload, err := json.Marshal(entries)
		if err != nil {
			return EndpointFingerprintSet{}, &inputError{message: "encoding OCI Repository revisions", cause: err}
		}
		set.byEndpoint[endpoint] = fmt.Sprintf("%x", sha256.Sum256(payload))
	}
	return set, nil
}
