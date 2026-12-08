// Package renderercapability decides whether the control plane as a whole may
// use a fleet template feature that older renderers cannot evaluate.
//
// A fleet template is parsed and rendered by several processes. If one of them
// predates a template function, it fails to parse any template that calls the
// function, and every device of that fleet stops being rendered. The control
// plane therefore may only start emitting such a template once every renderer
// that can reach it understands it.
//
// Liveness alone cannot establish that. A report from each role name does not
// rule out a second, older process of the same role that reports nothing,
// because an older build contains no reporting code at all and can never be
// made to speak. The decision instead combines two independently derived
// facts:
//
//  1. a complete inventory of the renderer processes that exist, obtained from
//     the deployment itself rather than from the processes (see
//     MembershipSource); and
//  2. a short-lived support report from each of them, naming the capability
//     tokens that process advertises.
//
// A process that exists but does not report is a hole in the evidence, which
// is exactly how an older build appears. The capability stays off until every
// member of the inventory reports support, and turns itself on, with no
// operator action, as soon as that becomes true.
//
// Absence is never evidence of support: an empty inventory, an unreachable
// inventory, an unreadable report store and an unknown deployment topology all
// leave the capability off.
package renderercapability

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// CapabilityDeviceHasImageMode is advertised by a renderer whose fleet
// template function map registers the OS-mode helper. A renderer that does not
// advertise it fails to parse a template calling the helper.
const CapabilityDeviceHasImageMode = "device-has-image-mode"

// Role is a renderer role name. The values are the identifiers the deployment
// already uses for these processes: the `flightctl.service` label value of the
// Kubernetes workload, and the podman container name of the quadlet unit.
// Using the deployment's own names is what lets an inventory taken from the
// deployment be matched against reports written by the processes.
type Role string

const (
	RoleAPI         Role = "flightctl-api"
	RoleWorker      Role = "flightctl-worker"
	RolePeriodic    Role = "flightctl-periodic"
	RoleDeltaWorker Role = "flightctl-delta-worker"
)

// rendererRoles are the roles that parse or render fleet templates.
//
// The API parses a fleet template to validate it, the worker renders device
// specifications from it, the delta worker renders candidate specifications,
// and the periodic service parses it to classify and rewrite OS-mode guards.
// The standalone binary is excluded deliberately: it renders deployment
// configuration at install time and never reads a fleet template.
var rendererRoles = []Role{RoleAPI, RoleWorker, RolePeriodic, RoleDeltaWorker}

// RendererRoles returns the roles that parse or render fleet templates.
func RendererRoles() []Role {
	return slices.Clone(rendererRoles)
}

// IsRenderer reports whether r parses or renders fleet templates.
func (r Role) IsRenderer() bool {
	return slices.Contains(rendererRoles, r)
}

// ParseRole resolves a renderer role name, rejecting anything else so that a
// mistyped roster cannot quietly shrink the set of processes that must report.
func ParseRole(s string) (Role, error) {
	role := Role(strings.TrimSpace(s))
	if !role.IsRenderer() {
		return "", fmt.Errorf("unknown renderer role %q, expected one of %s", s, joinRoles(rendererRoles))
	}
	return role, nil
}

func joinRoles(roles []Role) string {
	names := make([]string, 0, len(roles))
	for _, role := range roles {
		names = append(names, string(role))
	}
	return strings.Join(names, ", ")
}

// Member is one renderer process that the deployment says exists.
//
// Instance is the identity the process reports under: the pod name under
// Kubernetes, and the role name on a single host, where the container name is
// fixed and the container runtime admits only one container of that name.
type Member struct {
	Role     Role
	Instance string
}

// Report is what one renderer process publishes about itself.
//
// Capabilities carries tokens rather than a build version. A token states what
// the process can do, which is the question being asked, and stays meaningful
// across backports, downstream builds and development builds whose version
// string says nothing useful.
type Report struct {
	Role         Role      `json:"role"`
	Instance     string    `json:"instance"`
	Capabilities []string  `json:"capabilities"`
	ReportedAt   time.Time `json:"reportedAt"`
}

// Supports reports whether the process advertised capability.
func (r Report) Supports(capability string) bool {
	return slices.Contains(r.Capabilities, capability)
}

// Marshal encodes a report for the report store.
func (r Report) Marshal() ([]byte, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encoding renderer support report: %w", err)
	}
	return data, nil
}

// UnmarshalReport decodes a report written by Report.Marshal.
func UnmarshalReport(data []byte) (Report, error) {
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return Report{}, fmt.Errorf("decoding renderer support report: %w", err)
	}
	return report, nil
}

// reportKeyPrefix namespaces support reports in the shared key-value store.
// The trailing slash keeps a prefix scan from reaching any other key space.
const reportKeyPrefix = "renderer-support/v1/"

// ReportKey is the key a process publishes its support report under.
func ReportKey(instance string) string {
	return reportKeyPrefix + instance
}

// instanceFromReportKey recovers the instance an entry belongs to, reporting
// false for a key outside the report key space.
func instanceFromReportKey(key string) (string, bool) {
	instance, found := strings.CutPrefix(key, reportKeyPrefix)
	if !found || instance == "" {
		return "", false
	}
	return instance, true
}
