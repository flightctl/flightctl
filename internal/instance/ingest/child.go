package ingest

import (
	"strings"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
)

// ChildFromHello builds the reporting child state from the authenticated
// instance identity, its approved grants, and the latest Hello. The
// authenticated identity must come from the instance certificate; the Hello
// instance ID is deliberately not used as the identity because the instance
// service validates it separately.
//
// Hello's instances_below list is the child's reported descendants. It is the
// allowlist for forwarded source_instance values, and it is also what the
// parent uses to detect a forwarding loop.
func ChildFromHello(authenticatedInstanceID string, approved bool, grants []*instancev1.Grant, hello *instancev1.Hello) Child {
	child := Child{
		InstanceID: strings.TrimSpace(authenticatedInstanceID),
		Approved:   approved,
	}
	for _, grant := range grants {
		if grant == nil {
			continue
		}
		child.Grants = append(child.Grants, Grant{
			ChildOrganization:  grant.GetChildOrgId(),
			ParentOrganization: grant.GetParentOrgId(),
			GrantID:            grant.GetGrantId(),
		})
	}
	if hello == nil || hello.GetInstancesBelow() == nil {
		return child
	}
	for _, origin := range hello.GetInstancesBelow().GetInstances() {
		if origin == nil || strings.TrimSpace(origin.GetInstanceId()) == "" {
			continue
		}
		descendant := Descendant{InstanceID: origin.GetInstanceId()}
		for _, organization := range origin.GetOrganizations() {
			if organization == nil || strings.TrimSpace(organization.GetId()) == "" {
				continue
			}
			descendant.Organizations = append(descendant.Organizations, organization.GetId())
		}
		child.Descendants = append(child.Descendants, descendant)
	}
	return child
}
