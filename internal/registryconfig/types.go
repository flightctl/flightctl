package registryconfig

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

type Consumer string

const (
	ConsumerContainer Consumer = "container"
	ConsumerHelmChart Consumer = "helm-chart"
	ConsumerHelmImage Consumer = "helm-image"
	ConsumerOS        Consumer = "os"
)

type Candidate struct {
	OrganizationID uuid.UUID
	Repository     domain.Repository
}

type PullNeed struct {
	Reference string
	Consumer  Consumer
	User      string
	// Destination identifies the logical auth store shared by compatible consumers.
	Destination string
	// SuppressAuthentication leaves authored authentication in control while retaining trust and transport needs.
	SuppressAuthentication bool
}

type Outcome string

const (
	OutcomeUnmatched Outcome = "unmatched"
	OutcomeSelected  Outcome = "selected"
	OutcomeAllowed   Outcome = "allowed"
	OutcomeBlocked   Outcome = "blocked"
	OutcomeAmbiguous Outcome = "ambiguous"
)

// Composition contains credential selections and endpoint connection settings.
type Composition struct {
	Selections []Selection
	Endpoints  []EndpointConfig
}

// EndpointConfig contains the connection settings shared by needs at one host[:port].
// CABundle is canonical PEM containing only applicable Repository certificates;
// an empty bundle leaves trust to the client's defaults. Scheme and verification
// are explicit effective values. RepositoryNames lists all contributors in lexical order.
type EndpointConfig struct {
	Registry               string
	CABundle               string // PEM-encoded certificates.
	Scheme                 domain.OciRepoSpecScheme
	SkipServerVerification bool
	RepositoryNames        []string
}

type Selection struct {
	Need     PullNeed
	Registry string
	Scope    string
	Outcome  Outcome
	Supplier *domain.Repository
	// EndpointMatched is set by Compose when an enabled Repository matching this need contributes endpoint settings.
	EndpointMatched bool
}

type Composer interface {
	Compose(needs []PullNeed) (*Composition, error)
}

type SnapshotFactory func(orgID uuid.UUID, candidates []Candidate) (Composer, error)
