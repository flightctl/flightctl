package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	corev1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	corev1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agentlink"
	devicelogswire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	convertv1alpha1 "github.com/flightctl/flightctl/internal/api/convert/v1alpha1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	serverv1alpha1 "github.com/flightctl/flightctl/internal/api/server/v1alpha1"
	fcmiddleware "github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/auth"
	"github.com/flightctl/flightctl/internal/auth/authn"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/console"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/rendered"
	"github.com/flightctl/flightctl/internal/service"
	authproviderservice "github.com/flightctl/flightctl/internal/service/authprovider"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	certificatesigningrequestservice "github.com/flightctl/flightctl/internal/service/certificatesigningrequest"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	devicelogsservice "github.com/flightctl/flightctl/internal/service/devicelogs"
	enrollmentapprovalpolicyservice "github.com/flightctl/flightctl/internal/service/enrollmentapprovalpolicy"
	enrollmentconfigservice "github.com/flightctl/flightctl/internal/service/enrollmentconfig"
	enrollmenthookpolicyservice "github.com/flightctl/flightctl/internal/service/enrollmenthookpolicy"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	resourcesyncservice "github.com/flightctl/flightctl/internal/service/resourcesync"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/service/tpmcsr"
	updatercatalogservice "github.com/flightctl/flightctl/internal/service/updatercatalog"
	vulnerabilityfindingservice "github.com/flightctl/flightctl/internal/service/vulnerabilityfinding"
	"github.com/flightctl/flightctl/internal/store"
	authproviderstore "github.com/flightctl/flightctl/internal/store/authprovider"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	certificatesigningrequeststore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	enrollmentapprovalpolicystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	enrollmenthooknotifysecretsstore "github.com/flightctl/flightctl/internal/store/enrollmenthooknotifysecrets"
	enrollmenthookpolicystore "github.com/flightctl/flightctl/internal/store/enrollmenthookpolicy"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	labelsyncmappingstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	vulnerabilityfindingstore "github.com/flightctl/flightctl/internal/store/vulnerabilityfinding"
	transportv1alpha1 "github.com/flightctl/flightctl/internal/transport/v1alpha1"
	transportv1beta1 "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"gorm.io/gorm"
)

// customTransportHandler wraps the transport handler to exclude the auth validate endpoint
// since it's handled separately with stricter rate limiting
type customTransportHandler struct {
	*transportv1beta1.TransportHandler
}

// AuthValidate is overridden to return 404 for this handler
// since the auth validate endpoint is handled separately
func (c *customTransportHandler) AuthValidate(w http.ResponseWriter, r *http.Request, params corev1beta1.AuthValidateParams) {
	http.NotFound(w, r)
}

type Server struct {
	log                logrus.FieldLogger
	cfg                *config.Config
	db                 *gorm.DB
	ca                 *crypto.CAClient
	listener           net.Listener
	queuesProvider     queues.Provider
	consoleEndpointReg console.InternalSessionRegistration
	authN              *authn.MultiAuth
	authZ              auth.AuthZMiddleware

	// linkDispatcher starts requests on a device's agent link, wherever the
	// link is terminated. It is nil where the agent-facing server is not part
	// of this process, which is a composition this server tolerates and
	// reports rather than refuses.
	linkDispatcher *agentlink.Dispatcher
}

// New returns a new instance of a flightctl server.
func New(
	log logrus.FieldLogger,
	cfg *config.Config,
	db *gorm.DB,
	ca *crypto.CAClient,
	listener net.Listener,
	queuesProvider queues.Provider,
	consoleEndpointReg console.InternalSessionRegistration,
	linkDispatcher *agentlink.Dispatcher,
) *Server {
	return &Server{
		log:                log,
		cfg:                cfg,
		db:                 db,
		ca:                 ca,
		listener:           listener,
		queuesProvider:     queuesProvider,
		consoleEndpointReg: consoleEndpointReg,
		linkDispatcher:     linkDispatcher,
	}
}

// If we got back multiple errors of the format:
// Error at "/path/to/invalid/input": ...
// then we don't want to return all of them because it will be too
// much information for the user. We assume that the error for the
// longest path will contain the most relevant error, so return only
// that one.
var pathRegex = regexp.MustCompile(`Error at \"/(.*)\":`)

// OapiMultiErrorHandler handles multiple OpenAPI validation errors by selecting the most relevant one
func OapiMultiErrorHandler(errs openapi3.MultiError) (int, error) {
	if len(errs) == 0 {
		return http.StatusInternalServerError, nil
	}

	// Regex to extract the path inside quotes after "Error at "
	allMatchFormat := true
	var longestPathError error
	var longestPathErrorIndex int
	shortErrorMessages := make([]string, 0, len(errs))
	longestPathLength := -1

	for i, e := range errs {
		errMsg := e.Error()
		shortErr := strings.SplitN(errMsg, "\n", 2)[0] // Take everything until the first newline
		shortErrorMessages = append(shortErrorMessages, strings.TrimSpace(shortErr))

		matches := pathRegex.FindStringSubmatch(errMsg)
		if len(matches) < 2 {
			allMatchFormat = false
			break
		}

		// Extract the path and count the number of slashes
		path := matches[1]
		slashCount := strings.Count(path, "/")
		if slashCount > longestPathLength {
			longestPathError = e
			longestPathErrorIndex = i
			longestPathLength = slashCount
		}
	}

	if allMatchFormat && longestPathError != nil {
		shortErrorMessages = append(shortErrorMessages[:longestPathErrorIndex], shortErrorMessages[longestPathErrorIndex+1:]...)
		response := fmt.Errorf("%d API errors found. The most relevant is likely:\n%s\nOther errors found were:\n%s",
			len(errs),
			longestPathError.Error(),
			strings.Join(shortErrorMessages, "\n"))
		return http.StatusBadRequest, response
	}

	// Default to returning the original errors
	return http.StatusBadRequest, errs
}

// deviceLogMaxLines reads service.deviceLogs.maxLines, falling back to the
// default where the section is absent. A configuration that supplies the
// section with an unusable value was refused by config.Validate before the
// server reached here.
func (s *Server) deviceLogMaxLines() int64 {
	if s.cfg == nil || s.cfg.Service == nil || s.cfg.Service.DeviceLogs == nil {
		return devicelogswire.DefaultMaxLines
	}
	return s.cfg.Service.DeviceLogs.MaxLines
}

func (s *Server) Run(ctx context.Context) error {
	s.log.Println("Initializing async jobs")
	publisher, err := worker_client.QueuePublisher(ctx, s.queuesProvider)
	if err != nil {
		return err
	}
	defer publisher.Close()
	labelSyncPublisher, err := worker_client.LabelSyncQueuePublisher(ctx, s.queuesProvider)
	if err != nil {
		return err
	}
	defer labelSyncPublisher.Close()
	deltaPublisher, err := worker_client.DeltaQueuePublisher(ctx, s.queuesProvider)
	if err != nil {
		return err
	}
	defer deltaPublisher.Close()
	kvStore, err := kvstore.NewKVStore(ctx, s.log, s.cfg.KV.Hostname, s.cfg.KV.Port, s.cfg.KV.Password)
	if err != nil {
		return err
	}
	workerClient := worker_client.NewWorkerClient(publisher, s.log, worker_client.WithDeltaPublisher(deltaPublisher), worker_client.WithLabelSyncPublisher(labelSyncPublisher))

	s.log.Println("Initializing API server")

	// Construct stores for persistence and service handlers for resource workflows, each
	// wrapped with tracing. Wire owning services and provider interfaces explicitly, and
	// finish initializing the shared TPM verifier before serving requests.
	vulnerabilityEnabled := s.cfg.VulnerabilityReporting != nil && s.cfg.VulnerabilityReporting.Enabled

	deviceStore := devicestore.NewDeviceStore(s.db, s.log.WithField("pkg", "device-store"))
	fleetStore := fleetstore.NewFleetStore(s.db, s.log.WithField("pkg", "fleet-store"))
	enrollmentRequestStore := enrollmentrequeststore.NewEnrollmentRequestStore(s.db, s.log.WithField("pkg", "enrollmentrequest-store"))
	csrStore := certificatesigningrequeststore.NewCertificateSigningRequestStore(s.db, s.log.WithField("pkg", "csr-store"), s.cfg.CA.DeviceEnrollmentSignerName)
	templateVersionStore := templateversionstore.NewTemplateVersionStore(s.db, s.log.WithField("pkg", "templateversion-store"))
	repositoryStore := repositorystore.NewRepositoryStore(s.db, s.log.WithField("pkg", "repository-store"))
	resourceSyncStore := resourcesyncstore.NewResourceSyncStore(s.db, s.log.WithField("pkg", "resourcesync-store"))
	catalogStore := catalogstore.NewCatalogStore(s.db, s.log.WithField("pkg", "catalog-store"))
	eventStore := eventstore.NewEventStore(s.db, s.log.WithField("pkg", "event-store"))
	organizationStore := organizationstore.NewOrganizationStore(s.db)
	authProviderStore := authproviderstore.NewAuthProviderStore(s.db, s.log.WithField("pkg", "authprovider-store"))
	vulnerabilityFindingStore := vulnerabilityfindingstore.NewVulnerabilityFindingStore(s.db, s.log.WithField("pkg", "vulnerabilityfinding-store"))

	updaterProvider, err := updatercatalogservice.Bootstrap(ctx, s.db, s.cfg.FirmwareUpdaterCatalogFile)
	if err != nil {
		return fmt.Errorf("initialize approved updater catalog: %w", err)
	}

	eventsSvc := events.NewServiceHandler(eventStore, workerClient, s.log)

	repositorySvc := repositoryservice.WrapWithTracing(
		repositoryservice.NewServiceHandler(repositoryStore, eventsSvc, s.log))
	deviceSvc := deviceservice.WrapWithTracing(
		deviceservice.NewDeviceServiceHandler(deviceStore, catalogStore, fleetStore, eventsSvc, kvStore, s.cfg.Service.BaseAgentEndpointUrl, s.log,
			deviceservice.WithRepositoryGetter(repositorySvc.GetRepository), deviceservice.WithApprovedDescriptorProvider(updaterProvider)))
	fleetSvc := fleetservice.WrapWithTracing(
		fleetservice.NewServiceHandler(fleetStore, catalogStore, eventsSvc, s.log,
			fleetservice.WithRepositoryGetter(repositorySvc.GetRepository), fleetservice.WithApprovedDescriptorProvider(updaterProvider)))
	enrollmentHookPolicyStore := enrollmenthookpolicystore.NewStore(s.db, s.log.WithField("pkg", "enrollmenthookpolicy-store"))
	enrollmentHookPolicySvc := enrollmenthookpolicyservice.WrapWithTracing(
		enrollmenthookpolicyservice.NewServiceHandler(enrollmentHookPolicyStore, eventsSvc, s.log))
	enrollmentApprovalPolicyStore, err := enrollmentapprovalpolicystore.NewStore(s.db, s.log)
	if err != nil {
		return fmt.Errorf("initialize enrollment approval policy store: %w", err)
	}
	enrollmentExpressionValidator, err := enrollmentapprovalpolicyservice.NewCELExpressionValidator()
	if err != nil {
		return fmt.Errorf("initialize enrollment approval policy expression validator: %w", err)
	}
	enrollmentApprovalPolicyHandler, err := enrollmentapprovalpolicyservice.NewServiceHandler(enrollmentApprovalPolicyStore, enrollmentExpressionValidator, s.cfg.CA.DeviceEnrollmentSignerName, eventsSvc, s.log)
	if err != nil {
		return fmt.Errorf("initialize enrollment approval policy service: %w", err)
	}
	enrollmentApprovalPolicySvc := enrollmentapprovalpolicyservice.WrapWithTracing(enrollmentApprovalPolicyHandler)
	notifySecretsStore := enrollmenthooknotifysecretsstore.NewStore(s.db, s.log.WithField("pkg", "enrollmenthooknotifysecrets-store"))

	var tpmVerifier tpmcsr.Verifier
	csrSvc := certificatesigningrequestservice.WrapWithTracing(
		certificatesigningrequestservice.NewServiceHandler(csrStore, &tpmVerifier, s.ca, eventsSvc, s.log, s.cfg.Service.BaseAgentEndpointUrl, s.cfg.Service.BaseUIUrl))
	enrollmentRequestHandler, err := enrollmentrequestservice.NewServiceHandler(enrollmentRequestStore, deviceStore, csrSvc, s.ca, kvStore, eventsSvc, s.log, s.cfg.Service.TPMCAPaths, s.cfg.Service.BaseAgentEndpointUrl, s.cfg.Service.BaseUIUrl, enrollmentHookPolicySvc, notifySecretsStore)
	if err != nil {
		return fmt.Errorf("initialize enrollment request service: %w", err)
	}
	enrollmentRequestSvc := enrollmentrequestservice.WrapWithTracing(enrollmentRequestHandler)
	tpmVerifier = *tpmcsr.NewVerifier(enrollmentRequestSvc)
	templateVersionSvc := templateversionservice.WrapWithTracing(
		templateversionservice.NewServiceHandler(templateVersionStore, kvStore, eventsSvc, s.log))
	labelSyncMappingStore := labelsyncmappingstore.NewStore(s.db, s.log.WithField("pkg", "labelsyncmapping-store"))
	labelSyncMappingSvc, err := labelsyncmappingservice.NewService(labelSyncMappingStore, deviceStore, eventsSvc, s.log)
	if err != nil {
		return fmt.Errorf("failed initializing label-sync mapping service: %w", err)
	}
	catalogSvc := catalogservice.WrapWithTracing(
		catalogservice.NewServiceHandler(catalogStore, deviceStore, fleetStore, eventsSvc, s.log))
	resourceSyncSvc := resourcesyncservice.WrapWithTracing(
		resourcesyncservice.NewServiceHandler(resourceSyncStore, catalogSvc, fleetSvc, eventsSvc, s.log))
	eventSvc := eventservice.WrapWithTracing(
		eventservice.NewServiceHandler(eventStore, eventsSvc))
	organizationSvc := organizationservice.WrapWithTracing(
		organizationservice.NewServiceHandler(organizationStore))
	authProviderSvc := authproviderservice.WrapWithTracing(
		authproviderservice.NewServiceHandler(authProviderStore, eventsSvc, s.log))
	vulnerabilityFindingSvc := vulnerabilityfindingservice.WrapWithTracing(
		vulnerabilityfindingservice.NewServiceHandler(vulnerabilityFindingStore, deviceSvc, fleetSvc, eventsSvc, vulnerabilityEnabled, s.log))
	enrollmentConfigSvc := enrollmentconfigservice.WrapWithTracing(
		enrollmentconfigservice.NewServiceHandler(csrSvc, s.ca, s.cfg.Service.BaseAgentEndpointUrl, s.cfg.Service.BaseUIUrl))

	// Initialize auth with the authprovider service for OIDC provider access
	authN, err := auth.InitMultiAuth(s.cfg, s.log, authProviderSvc)
	if err != nil {
		return fmt.Errorf("failed initializing auth: %w", err)
	}
	s.authN = authN

	// Create auth proxies (token and userinfo)
	authTokenProxy := service.NewAuthTokenProxy(authN)
	authUserInfoProxy := service.NewAuthUserInfoProxy(authN)

	// Start auth provider loader
	go func() {
		if err := authN.Start(ctx); err != nil {
			s.log.Errorf("Failed to start auth provider loader: %v", err)
			return
		}
		s.log.Warn("Auth provider loader stopped unexpectedly")
	}()

	s.authZ, err = auth.InitMultiAuthZ(s.cfg, s.log)
	if err != nil {
		return fmt.Errorf("failed initializing authZ: %w", err)
	}

	// Start multiAuthZ to initialize cache lifecycle management
	if multiAuthZ, ok := s.authZ.(*auth.MultiAuthZ); ok {
		multiAuthZ.Start(ctx)
		s.log.Debug("Started MultiAuthZ with context-based cache lifecycle")
	}

	router := chi.NewRouter()

	// Create identity mapping middleware
	orgProvisioner, err := service.NewOrgProvisionerWithInitialMappings(
		catalogSvc,
		labelSyncMappingSvc,
		s.cfg.Organizations.InitialLabelSyncMappingsFile,
		s.log,
	)
	if err != nil {
		return fmt.Errorf("creating organization provisioner: %w", err)
	}
	identityMapper := service.NewIdentityMapper(organizationSvc, orgProvisioner, s.log)
	identityMapper.Start()
	defer identityMapper.Stop()
	identityMappingMiddleware := fcmiddleware.NewIdentityMappingMiddleware(identityMapper, s.log)

	// Create organization extraction and validation middleware once
	orgMiddleware := fcmiddleware.ExtractAndValidateOrg(fcmiddleware.QueryOrgIDExtractor, s.log)
	userAgentMiddleware := fcmiddleware.UserAgentLogger(s.log)

	authMiddewares := []func(http.Handler) http.Handler{
		auth.CreateAuthNMiddleware(s.authN, s.log),
		identityMappingMiddleware.MapIdentityToDB,
		orgMiddleware,
		auth.CreateAuthZMiddleware(s.authZ, s.log),
	}

	// general middleware stack for all route groups
	// request size limits should come before logging to prevent DoS attacks from filling logs
	router.Use(
		middleware.RequestSize(int64(s.cfg.Service.HttpMaxRequestSize)),
		fcmiddleware.RequestSizeLimiter(s.cfg.Service.HttpMaxUrlLength, s.cfg.Service.HttpMaxNumHeaders),
		fcmiddleware.SecurityHeaders,
		fcmiddleware.ContentSecurityPolicy(fcmiddleware.StrictCSP),
		fcmiddleware.RequestID,
		fcmiddleware.AddEventMetadataToCtx,
		fcmiddleware.ChiLoggerWithAPIVersionTag(),
		middleware.Recoverer,
		userAgentMiddleware,
	)

	// Create version negotiator with v1beta1 as default
	negotiator := versioning.NewNegotiator(versioning.V1Beta1, server.MetadataResolver)

	// Log retrieval needs a link to the device, which only a process that also
	// terminates agent connections has. Where this one does not, the endpoint
	// still validates and still answers -- it reports that no link can be
	// reached -- rather than being left as a nil service that panics on its
	// first caller.
	var deviceLogsSvc devicelogsservice.Service
	if s.linkDispatcher != nil {
		deviceLogsHandler, err := devicelogsservice.NewServiceHandler(deviceSvc, s.linkDispatcher, s.deviceLogMaxLines(), s.log)
		if err != nil {
			return fmt.Errorf("failed initializing device logs service: %w", err)
		}
		deviceLogsSvc = devicelogsservice.WrapWithTracing(deviceLogsHandler)
	} else {
		s.log.Warning("No agent link dispatcher: device log retrieval will report every device as unreachable")
		deviceLogsSvc = devicelogsservice.WrapWithTracing(devicelogsservice.NewUnavailableServiceHandler())
	}

	handlerV1Beta1 := transportv1beta1.NewTransportHandler(
		authProviderSvc, csrSvc, deviceSvc, deviceLogsSvc, enrollmentApprovalPolicySvc, enrollmentHookPolicySvc, labelSyncMappingSvc, enrollmentRequestSvc, enrollmentConfigSvc, eventSvc,
		fleetSvc, organizationSvc, repositorySvc, resourceSyncSvc, templateVersionSvc,
		convertv1beta1.NewConverter(),
		s.authN, authTokenProxy, authUserInfoProxy, s.authZ,
	)

	// Create v1beta1 router with OpenAPI validation
	v1beta1Swagger, err := corev1beta1.GetSpec()
	if err != nil {
		return fmt.Errorf("failed loading v1beta1 swagger spec: %w", err)
	}
	v1beta1OapiMiddleware := newV1Beta1OapiMiddleware(v1beta1Swagger)

	routerV1Beta1 := versioning.NewRouter(versioning.RouterConfig{
		Middlewares: []versioning.Middleware{v1beta1OapiMiddleware},
		RegisterRoutes: func(r chi.Router) {
			server.HandlerWithOptions(&customTransportHandler{handlerV1Beta1}, server.ChiServerOptions{
				BaseRouter: r,
				ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
					OapiErrorHandlerForVersion(versioning.V1Beta1)(w, err.Error(), http.StatusBadRequest)
				},
			})
		},
	})

	// Create v1alpha1 router with OpenAPI validation (for alpha-stage resources like Catalog)
	v1alpha1Swagger, err := corev1alpha1.GetSpec()
	if err != nil {
		return fmt.Errorf("failed loading v1alpha1 swagger spec: %w", err)
	}
	v1alpha1OapiMiddleware := oapimiddleware.OapiRequestValidatorWithOptions(v1alpha1Swagger, &oapimiddleware.Options{
		ErrorHandler:          OapiErrorHandlerForVersion(versioning.V1Alpha1),
		MultiErrorHandler:     OapiMultiErrorHandler,
		SilenceServersWarning: true,
	})

	// Create v1alpha1 transport handler for alpha-stage resources (Catalog).
	handlerV1Alpha1 := transportv1alpha1.NewTransportHandler(
		catalogSvc, vulnerabilityFindingSvc, convertv1alpha1.NewConverter(),
	)

	routerV1Alpha1 := versioning.NewRouter(versioning.RouterConfig{
		Middlewares: []versioning.Middleware{v1alpha1OapiMiddleware},
		RegisterRoutes: func(r chi.Router) {
			serverv1alpha1.HandlerWithOptions(handlerV1Alpha1, serverv1alpha1.ChiServerOptions{
				BaseRouter: r,
				ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
					OapiErrorHandlerForVersion(versioning.V1Alpha1)(w, err.Error(), http.StatusBadRequest)
				},
			})
		},
	})

	// Create negotiated router with version-specific sub-routers
	negotiatedRouter, err := versioning.NewNegotiatedRouter(
		negotiator.NegotiateMiddleware,
		map[versioning.Version]chi.Router{
			versioning.V1Beta1:  routerV1Beta1,
			versioning.V1Alpha1: routerV1Alpha1,
		},
		versioning.V1Beta1,
	)
	if err != nil {
		return fmt.Errorf("failed to create negotiated router: %w", err)
	}

	// a group is a new mux copy, with its own copy of the middleware stack
	// this one handles the OpenAPI handling of the service (excluding auth validate endpoint)
	// Versioned API endpoints at /api/v1
	router.Route(server.ServerUrlApiv1, func(r chi.Router) {
		// Add general rate limiting (only if configured and enabled)
		ConfigureRateLimiterFromConfig(
			r,
			s.cfg.Service.RateLimit,
			RateLimitScopeGeneral,
		)

		// Auth middlewares (shared by all versions)
		r.Use(authMiddewares...)

		// Auth validate with stricter rate limiting (separate group)
		// This ensures it gets all the necessary middleware with stricter rate limiting
		r.Group(func(r chi.Router) {
			r.Use(negotiator.NegotiateMiddleware)
			r.Use(v1beta1OapiMiddleware)
			ConfigureRateLimiterFromConfig(
				r,
				s.cfg.Service.RateLimit,
				RateLimitScopeAuth,
			)

			wrapper := &server.ServerInterfaceWrapper{
				Handler:            handlerV1Beta1,
				HandlerMiddlewares: nil,
				ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
					OapiErrorHandlerForVersion(versioning.V1Beta1)(w, err.Error(), http.StatusBadRequest)
				},
			}
			r.Get("/auth/validate", wrapper.AuthValidate)
		})

		// Register all other endpoints with general rate limiting (already applied at router level)
		// Negotiated API endpoints
		r.Mount("/", negotiatedRouter)
	})

	// Backward-compatible /corev1beta1/version endpoint (redirects to same handler as /corev1beta1/v1/version)
	router.Get("/api/version", handlerV1Beta1.GetVersion)

	// health endpoints: bypass OpenAPI + auth, but keep global safety middlewares
	router.Group(func(r chi.Router) {
		if s.cfg != nil && s.cfg.Service != nil && s.cfg.Service.HealthChecks != nil && s.cfg.Service.HealthChecks.Enabled {
			hc := s.cfg.Service.HealthChecks
			r.Method(http.MethodGet, hc.ReadinessPath,
				ReadyzHandler(time.Duration(hc.ReadinessTimeout), &store.DBHealthChecker{DB: s.db}, s.queuesProvider))
			r.Method(http.MethodGet, hc.LivenessPath, HealthzHandler())
		}
	})

	// ws handling
	router.Group(func(r chi.Router) {
		r.Use(fcmiddleware.CreateRouteExistsMiddleware(r))
		r.Use(authMiddewares...)
		// Add websocket rate limiting (only if configured and enabled)
		ConfigureRateLimiterFromConfig(
			r,
			s.cfg.Service.RateLimit,
			RateLimitScopeGeneral,
		)

		consoleSessionManager := console.NewConsoleSessionManager(deviceSvc, s.log, s.consoleEndpointReg, rendered.Bus.Instance())
		ws := transportv1beta1.NewWebsocketHandler(s.ca, s.log, consoleSessionManager)
		ws.RegisterRoutes(r)
	})

	handler := otelhttp.NewHandler(router, "http-server", otelhttp.WithServerName(s.cfg.Service.Address))
	srv := fcmiddleware.NewHTTPServer(handler, s.log, s.cfg.Service.Address, s.cfg)

	go func() {
		<-ctx.Done()
		s.log.Println("Shutdown signal received:", ctx.Err())
		ctxTimeout, cancel := context.WithTimeout(context.Background(), GracefulShutdownTimeout)
		defer cancel()

		srv.SetKeepAlivesEnabled(false)
		_ = srv.Shutdown(ctxTimeout)
		kvStore.Close()
		s.queuesProvider.Stop()
		s.queuesProvider.Wait()
	}()

	s.log.Printf("Listening on %s...", s.listener.Addr().String())
	if err := srv.Serve(s.listener); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

// newV1Beta1OapiMiddleware builds the v1beta1 request validator. Operations
// may declare a security requirement in the spec; authentication itself is
// enforced by the auth middleware, so the validator must not reject requests
// for lack of an AuthenticationFunc.
func newV1Beta1OapiMiddleware(swagger *openapi3.T) func(http.Handler) http.Handler {
	return oapimiddleware.OapiRequestValidatorWithOptions(swagger, &oapimiddleware.Options{
		Options:               openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		ErrorHandler:          OapiErrorHandlerForVersion(versioning.V1Beta1),
		MultiErrorHandler:     OapiMultiErrorHandler,
		SilenceServersWarning: true, // Suppress Host header mismatch warnings
	})
}
