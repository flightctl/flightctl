package spec

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/firmwarepolicy"
	generated "github.com/flightctl/flightctl/internal/api/client/agent"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	agentserver "github.com/flightctl/flightctl/internal/api/server/agent"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/device"
	agenttransport "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestPublisherStartsFirmwarePolicyWithoutNewRender(t *testing.T) {
	v := setupWithInitialVersion(t, "7")
	defer v.finish()
	org := uuid.New()
	identity := middleware.NewAgentIdentity(v.deviceName, org.String(), v.deviceName, time.Now().Add(time.Hour))
	svc := device.NewMockService(v.ctrl)
	handler := agenttransport.NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
	swagger, err := agentapi.GetSpec()
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		r.Use(oapimiddleware.OapiRequestValidatorWithOptions(swagger, &oapimiddleware.Options{SilenceServersWarning: true}))
		agentserver.HandlerWithOptions(handler, agentserver.ChiServerOptions{BaseRouter: r})
	})
	router.Route("/internal", handler.RegisterPrivateRoutes)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(util.WithOrganizationID(r.Context(), org), consts.IdentityCtxKey, identity)
		router.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer server.Close()

	httpClient, err := generated.NewClientWithResponses(server.URL + "/api/v1")
	require.NoError(t, err)
	management := client.NewManagement(httpClient, nil)
	dataDir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	receiverManagement := client.NewMockManagement(v.ctrl)
	receiver, err := firmwarepolicy.New(v.deviceName, dataDir, rw, receiverManagement, log.NewPrefixLogger(""))
	require.NoError(t, err)
	v.notifier.SetClient(management)
	v.notifier.SetFirmwareEnabled(true)
	v.notifier.SetFirmwarePolicyReceiver(receiver)

	ctx, cancel := context.WithTimeout(v.ctx, 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		receiver.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	renderParams := domain.GetRenderedDeviceParams{KnownRenderedVersion: lo.ToPtr("7")}
	gomock.InOrder(
		svc.EXPECT().GetRenderedDeviceWithFirmwarePolicyCheck(gomock.Any(), org, v.deviceName, renderParams).
			Return(nil, false, domain.StatusNoContent()),
		svc.EXPECT().GetRenderedDeviceWithFirmwarePolicyCheck(gomock.Any(), org, v.deviceName, renderParams).
			Return(nil, true, domain.StatusNoContent()),
	)
	require.NoError(t, v.notifier.pollAndPublish(ctx))
	require.False(t, receiver.PolicyRequired())

	view, err := policy.New(1, nil, nil)
	require.NoError(t, err)
	receiverManagement.EXPECT().GetFirmwarePolicy(gomock.Any(), v.deviceName, policy.Receipt{}).Return(&view, http.StatusOK, nil)
	receiverManagement.EXPECT().AcknowledgeFirmwarePolicy(gomock.Any(), v.deviceName, gomock.Any()).Return(http.StatusNoContent, nil).AnyTimes()
	require.NoError(t, v.notifier.pollAndPublish(ctx))
	require.True(t, receiver.PolicyRequired())
	// Once activated, the publisher stops checking stored intent on spec polls.
	svc.EXPECT().GetRenderedDeviceWithFirmwarePolicyCheck(gomock.Any(), org, v.deviceName, renderParams).Return(nil, false, domain.StatusNoContent())
	require.NoError(t, v.notifier.pollAndPublish(ctx))

	path := filepath.Join(dataDir, "firmware", "policy.json")
	require.Eventually(t, func() bool {
		data, err := rw.ReadFileLimited(path, policy.MaxWireBytes)
		if err != nil {
			return false
		}
		retained, err := policy.ParseView(data)
		return err == nil && retained.Revision == view.Revision && retained.Digest == view.Digest
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, "7", v.notifier.lastKnownVersion)
	_, published, err := v.watcher.TryPop()
	require.NoError(t, err)
	require.False(t, published)
}
