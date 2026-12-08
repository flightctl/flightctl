package renderercapability

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// ErrInventoryUnavailable means the renderer inventory could not be
// established. It is returned rather than an empty inventory so that an
// unreachable or unrecognized deployment can never be mistaken for one with no
// older renderers left in it.
var ErrInventoryUnavailable = errors.New("renderer inventory unavailable")

// MembershipSource enumerates the renderer processes a deployment contains.
//
// An implementation must be complete: every process that can parse or render a
// fleet template has to appear, whether or not it reports anything about
// itself. Completeness is what makes a missing report meaningful, so an
// implementation that cannot enumerate every process returns an error wrapping
// ErrInventoryUnavailable instead of a partial list.
type MembershipSource interface {
	// Members returns every renderer process the deployment currently has.
	Members(ctx context.Context) ([]Member, error)
	// Describe names the evidence the source relies on, for operator-facing
	// messages explaining why a capability is off.
	Describe() string
}

// unknownTopologySource is the source of a deployment whose topology was not
// recognized. It never produces an inventory, so a deployment this code has
// not been taught to enumerate keeps every gated capability off instead of
// assuming the deployment holds no older renderer.
type unknownTopologySource struct {
	reason string
}

// NewUnknownTopologySource returns a source that always reports the inventory
// as unavailable, explaining why.
func NewUnknownTopologySource(reason string) MembershipSource {
	return unknownTopologySource{reason: reason}
}

func (s unknownTopologySource) Members(context.Context) ([]Member, error) {
	return nil, fmt.Errorf("%w: %s", ErrInventoryUnavailable, s.reason)
}

func (s unknownTopologySource) Describe() string {
	return "unrecognized deployment topology"
}

// singleHostSource enumerates the renderers of a deployment that runs one
// container per role on a single host, as the quadlet and RPM packaging do.
//
// Completeness rests on the container names those units pin. Each renderer
// unit fixes its container name, and a container runtime admits only one
// container of a given name on a host, so a role cannot have a second,
// unreported instance hiding behind the one that reports. Enumerating the
// roster is therefore enough to enumerate the processes.
//
// The roster is declared by the generated deployment configuration, not by an
// operator: the same rendering step that writes the unit files writes the
// roster, so the two cannot disagree without the deployment itself changing.
type singleHostSource struct {
	roster []Role
}

// NewSingleHostSource returns a source for a single-host deployment with the
// given renderer roster. An empty roster is rejected, because a deployment
// with no declared renderers would otherwise satisfy every capability
// vacuously.
func NewSingleHostSource(roster []Role) (MembershipSource, error) {
	if len(roster) == 0 {
		return nil, fmt.Errorf("%w: the single-host renderer roster is empty", ErrInventoryUnavailable)
	}
	seen := make(map[Role]struct{}, len(roster))
	ordered := make([]Role, 0, len(roster))
	for _, role := range roster {
		if !role.IsRenderer() {
			return nil, fmt.Errorf("%w: %q is not a renderer role", ErrInventoryUnavailable, role)
		}
		if _, duplicate := seen[role]; duplicate {
			continue
		}
		seen[role] = struct{}{}
		ordered = append(ordered, role)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	return singleHostSource{roster: ordered}, nil
}

func (s singleHostSource) Members(context.Context) ([]Member, error) {
	members := make([]Member, 0, len(s.roster))
	for _, role := range s.roster {
		members = append(members, Member{Role: role, Instance: SingleHostInstance(role)})
	}
	return members, nil
}

func (s singleHostSource) Describe() string {
	return fmt.Sprintf("single-host renderer roster (%s)", joinRoles(s.roster))
}

// SingleHostInstance is the identity a renderer reports under on a single
// host. The container name is already unique per role there, so the role name
// identifies the process without needing a per-process identifier that the
// inventory has no way to learn.
func SingleHostInstance(role Role) string {
	return string(role)
}
