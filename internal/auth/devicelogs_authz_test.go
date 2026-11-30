package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/auth/authz"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The separation of devices/logs from devices/console is the point of the
// subresource, and a separation is only real if it is enforced in both
// directions. These tests run the whole authorization chain a caller's
// request actually takes -- URL path, the generated metadata registry that
// turns it into a resource and an action, the authorization middleware, and
// the decision underneath -- rather than any one link of it.
//
// Both endpoints are asserted together and through the same middleware
// because that is how the server composes them: the ws route group that
// serves the console and the API route group that serves the logs are given
// the same authMiddewares slice, so a divergence between them here would be a
// divergence in production.

const (
	logsPath       = "https://fctl.io/api/v1/devices/dev-01/logs"
	consolePath    = "wss://fctl.io/ws/v1/devices/dev-01/console"
	appConsolePath = "wss://fctl.io/ws/v1/devices/dev-01/applications/app-01/console"
)

// quietLogger keeps a denial, which is logged at error level, from writing
// the test's own expectations to the suite output.
func quietLogger() *logrus.Logger {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return log
}

// serveAuthZ runs one request through the real authorization middleware and
// returns the status. The handler behind it answers 200, so the status is the
// authorization decision and nothing else.
func serveAuthZ(authZ AuthZMiddleware, ctx context.Context, url string) int {
	handler := CreateAuthZMiddleware(authZ, quietLogger())(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))

	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Code
}

// roleContext builds the context a request carries once the identity-mapping
// and organization middlewares ahead of authorization have run: a mapped
// identity holding the given roles, in the organization the request selected.
func roleContext(roles ...string) context.Context {
	orgID := uuid.New()
	org := &model.Organization{ID: orgID, ExternalID: "test-org", DisplayName: "Test Organization"}
	mapped := identity.NewMappedIdentity("testuser", "testuser",
		[]*model.Organization{org}, map[string][]string{orgID.String(): roles}, false, nil)

	ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mapped)
	return util.WithOrganizationID(ctx, orgID)
}

// grantOnly authorizes exactly one resource and operation and refuses
// everything else.
//
// It stands for a principal a deployment's own authorization backend may
// define but the built-in role table cannot: every shipped role that holds
// console access also holds log access, so the console-only direction has no
// built-in role to express it. What it isolates is the property that makes
// such a principal possible at all -- that each route asks about its own
// resource and acts on that answer alone.
type grantOnly struct {
	resource string
	op       string
}

func (g grantOnly) CheckPermission(_ context.Context, resource, op string) (bool, error) {
	return resource == g.resource && op == g.op, nil
}

func (g grantOnly) GetUserPermissions(context.Context) (*api.PermissionList, error) {
	return nil, nil
}

func TestDeviceLogsAndConsoleAreAuthorizedIndependently(t *testing.T) {
	testCases := []struct {
		name            string
		granted         grantOnly
		logs            int
		console         int
		applicationCons int
	}{
		{
			name:            "When a principal holds devices/logs alone it should retrieve logs and be refused both consoles",
			granted:         grantOnly{resource: "devices/logs", op: "get"},
			logs:            http.StatusOK,
			console:         http.StatusForbidden,
			applicationCons: http.StatusForbidden,
		},
		{
			name:            "When a principal holds devices/console alone it should open a console and be refused logs",
			granted:         grantOnly{resource: "devices/console", op: "get"},
			logs:            http.StatusForbidden,
			console:         http.StatusOK,
			applicationCons: http.StatusForbidden,
		},
		{
			name:            "When a principal holds the application console alone it should reach neither the device console nor logs",
			granted:         grantOnly{resource: "devices/applications/console", op: "get"},
			logs:            http.StatusForbidden,
			console:         http.StatusForbidden,
			applicationCons: http.StatusOK,
		},
		{
			name:            "When a principal holds devices alone the subresources should not come with it",
			granted:         grantOnly{resource: "devices", op: "get"},
			logs:            http.StatusForbidden,
			console:         http.StatusForbidden,
			applicationCons: http.StatusForbidden,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			assert.Equal(t, tc.logs, serveAuthZ(tc.granted, ctx, logsPath), "device logs")
			assert.Equal(t, tc.console, serveAuthZ(tc.granted, ctx, consolePath), "device console")
			assert.Equal(t, tc.applicationCons, serveAuthZ(tc.granted, ctx, appConsolePath), "application console")
		})
	}
}

func TestDeviceLogsRoleDefaultsThroughTheAuthorizationChain(t *testing.T) {
	// The shipped roles, decided by the real role table rather than by a
	// stub, so the outcome asserted is the one a caller would see.
	//
	// What this pins is the *outcome*, which is not the same as pinning every
	// entry that produces it. The viewer's log access would survive its
	// explicit devices/logs entry being deleted, because the viewer's
	// wildcard grants get on everything that is not explicitly denied; the
	// explicit entry exists so the grant is deliberate, survives a future
	// narrowing of that wildcard, and reaches the generated ClusterRoles.
	// That entry is pinned by TestResourcePermissions_DeviceLogsSubresource
	// in internal/auth/authz, which reads the table directly. The denials
	// below have no such backstop and are load-bearing here.
	authZ := authz.NewStaticAuthZ(quietLogger())

	testCases := []struct {
		name    string
		role    string
		logs    int
		console int
	}{
		{
			// The headline case: a viewer diagnoses a device without ever
			// gaining the ability to run a command on it. The refusal is the
			// half that only this role's explicit denial produces.
			name:    "When a viewer asks it should retrieve logs and be refused the console",
			role:    api.RoleViewer,
			logs:    http.StatusOK,
			console: http.StatusForbidden,
		},
		{
			// The operator's console access is inherited from its wildcard
			// and this feature neither grants nor removes it.
			name:    "When an operator asks it should retrieve logs and keep its console access",
			role:    api.RoleOperator,
			logs:    http.StatusOK,
			console: http.StatusOK,
		},
		{
			name:    "When an admin asks it should reach both through the wildcard",
			role:    api.RoleAdmin,
			logs:    http.StatusOK,
			console: http.StatusOK,
		},
		{
			name:    "When an installer asks it should reach neither",
			role:    api.RoleInstaller,
			logs:    http.StatusForbidden,
			console: http.StatusForbidden,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := roleContext(tc.role)
			assert.Equal(t, tc.logs, serveAuthZ(authZ, ctx, logsPath), "device logs")
			assert.Equal(t, tc.console, serveAuthZ(authZ, ctx, consolePath), "device console")
		})
	}
}

func TestDeviceLogsAuthorizationIsOrganizationScoped(t *testing.T) {
	authZ := authz.NewStaticAuthZ(quietLogger())

	// A viewer in one organization is nobody in another. The roles are held
	// per organization, and the request's organization is what decides which
	// set applies.
	granted := uuid.New()
	other := uuid.New()
	org := &model.Organization{ID: granted, ExternalID: "test-org", DisplayName: "Test Organization"}
	mapped := identity.NewMappedIdentity("testuser", "testuser",
		[]*model.Organization{org}, map[string][]string{granted.String(): {api.RoleViewer}}, false, nil)

	base := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mapped)

	assert.Equal(t, http.StatusOK, serveAuthZ(authZ, util.WithOrganizationID(base, granted), logsPath),
		"the organization the viewer holds a role in")
	assert.Equal(t, http.StatusForbidden, serveAuthZ(authZ, util.WithOrganizationID(base, other), logsPath),
		"an organization the viewer holds no role in")
}

func TestDeviceLogsRouteResolvesToItsOwnResource(t *testing.T) {
	// The tests above read a denial as evidence of a decision, so a route
	// that resolved to no resource at all -- and was therefore refused before
	// any decision was taken -- would pass them for the wrong reason. This
	// pins the resource and action each route actually asks about.
	testCases := []struct {
		name     string
		url      string
		resource string
	}{
		{name: "device logs", url: logsPath, resource: "devices/logs"},
		{name: "device console", url: consolePath, resource: "devices/console"},
		{name: "application console", url: appConsolePath, resource: "devices/applications/console"},
	}

	for _, tc := range testCases {
		t.Run("When the "+tc.name+" route is authorized it should ask about "+tc.resource, func(t *testing.T) {
			var asked []string
			spy := &recordingAuthZ{
				onCheck: func(resource, op string) (bool, error) {
					asked = append(asked, resource+":"+op)
					return true, nil
				},
			}

			require.Equal(t, http.StatusOK, serveAuthZ(spy, context.Background(), tc.url))
			assert.Equal(t, []string{tc.resource + ":get"}, asked)
		})
	}
}

// recordingAuthZ reports which resource and operation the middleware asked
// about, which is the half of the decision the role table cannot show.
type recordingAuthZ struct {
	onCheck func(resource, op string) (bool, error)
}

func (r *recordingAuthZ) CheckPermission(_ context.Context, resource, op string) (bool, error) {
	return r.onCheck(resource, op)
}

func (r *recordingAuthZ) GetUserPermissions(context.Context) (*api.PermissionList, error) {
	return nil, nil
}
