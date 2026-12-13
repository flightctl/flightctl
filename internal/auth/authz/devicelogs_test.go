package authz

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/org/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestResourcePermissions_DeviceLogsSubresource(t *testing.T) {
	require := require.New(t)

	// Naming the resource explicitly where the wildcard would already grant it
	// makes the grant deliberate and survives a future narrowing of "*".
	require.Equal([]string{"get"}, resourcePermissions[v1beta1.RoleViewer]["devices/logs"])
	require.Equal([]string{"get"}, resourcePermissions[v1beta1.RoleOperator]["devices/logs"])

	for _, role := range []string{v1beta1.RoleOrgAdmin, v1beta1.RoleAdmin, v1beta1.RoleInstaller} {
		_, named := resourcePermissions[role]["devices/logs"]
		require.False(named, "%s should not name devices/logs explicitly", role)
	}
}

func TestResourcePermissions_DeviceLogsIsIndependentOfConsole(t *testing.T) {
	require := require.New(t)

	// A viewer may read logs but not open a console; the console denials stay
	// as they were.
	require.Empty(resourcePermissions[v1beta1.RoleViewer]["devices/console"])
	require.Empty(resourcePermissions[v1beta1.RoleViewer]["devices/applications/console"])
	require.Equal([]string{"get"}, resourcePermissions[v1beta1.RoleViewer]["devices/logs"])

	// The operator's console access stays inherited from the wildcard.
	_, namedConsole := resourcePermissions[v1beta1.RoleOperator]["devices/console"]
	require.False(namedConsole)
	require.Equal([]string{"get", "list"}, resourcePermissions[v1beta1.RoleOperator]["*"])
}

// grants reports whether a caller holding role may perform op on resource.
func grants(t *testing.T, role, resource, op string) bool {
	t.Helper()
	orgID := uuid.New()
	testOrg := &model.Organization{ID: orgID, ExternalID: "test-org", DisplayName: "Test Organization"}
	mappedIdentity := identity.NewMappedIdentity("testuser", "testuser", []*model.Organization{testOrg},
		map[string][]string{orgID.String(): {role}}, false, nil)
	ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mappedIdentity)
	ctx = util.WithOrganizationID(ctx, orgID)

	allowed, err := NewStaticAuthZ(logrus.New()).CheckPermission(ctx, resource, op)
	require.NoError(t, err)
	return allowed
}

func TestStaticAuthZGrantsDeviceLogsSeparatelyFromConsole(t *testing.T) {
	testCases := []struct {
		role        string
		logs        bool
		console     bool
		appConsole  bool
		description string
	}{
		{role: v1beta1.RoleViewer, logs: true, description: "a viewer may read logs but may not open a console"},
		{role: v1beta1.RoleOperator, logs: true, console: true, appConsole: true},
		{role: v1beta1.RoleAdmin, logs: true, console: true, appConsole: true},
		{role: v1beta1.RoleOrgAdmin, logs: true, console: true, appConsole: true},
		{role: v1beta1.RoleInstaller, description: "an installer gets neither"},
	}
	for _, tc := range testCases {
		t.Run("When the caller holds "+tc.role+" it should be granted accordingly", func(t *testing.T) {
			require := require.New(t)
			require.Equal(tc.logs, grants(t, tc.role, "devices/logs", "get"))
			require.Equal(tc.console, grants(t, tc.role, "devices/console", "get"))
			require.Equal(tc.appConsole, grants(t, tc.role, "devices/applications/console", "get"))
		})
	}
}

func TestExpandPermissionsEmitsAGetOnlyDeviceLogsRule(t *testing.T) {
	require := require.New(t)

	resources := []string{"devices", "devices/logs", "devices/console", "devices/applications/console"}
	for _, role := range []string{v1beta1.RoleViewer, v1beta1.RoleOperator} {
		expanded := ExpandPermissions(resourcePermissions[role], resources)
		require.Equal([]string{"get"}, expanded["devices/logs"], "%s should get a get-only devices/logs rule", role)
	}

	viewer := ExpandPermissions(resourcePermissions[v1beta1.RoleViewer], resources)
	require.NotContains(viewer, "devices/console", "an explicit denial should emit no rule")
}
