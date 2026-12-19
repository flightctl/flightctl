package imagebuilder_api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	api "github.com/flightctl/flightctl/api/imagebuilder/v1alpha1"
	fcmiddleware "github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/auth"
	"github.com/flightctl/flightctl/internal/auth/authn"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/imagebuilder_api/api/server"
	ibconvert "github.com/flightctl/flightctl/internal/imagebuilder_api/convert/v1alpha1"
	ibdomain "github.com/flightctl/flightctl/internal/imagebuilder_api/domain"
	"github.com/flightctl/flightctl/internal/imagebuilder_api/service"
	imagebuilderstore "github.com/flightctl/flightctl/internal/imagebuilder_api/store"
	"github.com/flightctl/flightctl/internal/imagebuilder_api/transport"
	"github.com/flightctl/flightctl/internal/kvstore"
	internalservice "github.com/flightctl/flightctl/internal/service"
	authproviderservice "github.com/flightctl/flightctl/internal/service/authprovider"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	"github.com/flightctl/flightctl/internal/service/events"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	authproviderstore "github.com/flightctl/flightctl/internal/store/authprovider"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	labelsyncmappingstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"gorm.io/gorm"
)

const (
	gracefulShutdownTimeout = 5 * time.Second
)

// Server represents the ImageBuilder API server
type Server struct {
	log               logrus.FieldLogger
	cfg               *config.Config
	imageBuilderStore imagebuilderstore.Store
	db                *gorm.DB
	catalogSvc        catalogservice.Service
	organizationSvc   organizationservice.Service
	orgProvisioner    *internalservice.OrgProvisioner
	authProviderStore authproviderstore.Store
	eventsSvc         events.Service
	kvStore           kvstore.KVStore
	queuesProvider    queues.Provider
	service           service.Service
	authN             *authn.MultiAuth
	authZ             auth.AuthZMiddleware
}

// New returns a new instance of an ImageBuilder API server.
func New(
	log logrus.FieldLogger,
	cfg *config.Config,
	imageBuilderStore imagebuilderstore.Store,
	db *gorm.DB,
	kvStore kvstore.KVStore,
	queuesProvider queues.Provider,
) (*Server, error) {
	ctx := context.Background()

	// Create queue producer for imagebuild queue
	var queueProducer queues.QueueProducer
	var organizationOptions []organizationservice.Option
	if queuesProvider != nil {
		var err error
		queueProducer, err = queuesProvider.NewQueueProducer(ctx, consts.ImageBuildTaskQueue)
		if err != nil {
			return nil, fmt.Errorf("failed to create imagebuild queue producer: %w", err)
		}
		organizationOptions = append(organizationOptions,
			organizationservice.WithOrganizationCreatedPublisher(worker_client.NewOrganizationCreatedPublisher(queuesProvider), log))
	}

	catalogStore := catalogstore.NewCatalogStore(db, log.WithField("pkg", "catalog-store"))
	repositoryStore := repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
	eventStore := eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
	// nil worker_client: events are stored in DB for audit/logging but are not pushed to
	// TaskQueue - events are manually enqueued to ImageBuildTaskQueue instead.
	eventsSvc := events.NewServiceHandler(eventStore, nil, log)
	organizationStore := organizationstore.NewOrganizationStore(db)
	labelSyncMappingStore := labelsyncmappingstore.NewStore(db, log.WithField("pkg", "labelsyncmapping-store"))
	labelSyncMappingSvc, err := labelsyncmappingservice.NewService(labelSyncMappingStore, nil, nil, log)
	if err != nil {
		return nil, fmt.Errorf("failed initializing LabelSyncMapping service: %w", err)
	}
	authProviderStore := authproviderstore.NewAuthProviderStore(db, log.WithField("pkg", "authprovider-store"))
	catalogSvc := catalogservice.WrapWithTracing(catalogservice.NewServiceHandler(catalogStore, nil, nil, eventsSvc, log))
	repositorySvc := repositoryservice.WrapWithTracing(repositoryservice.NewServiceHandler(repositoryStore, eventsSvc, log))
	organizationSvc := organizationservice.WrapWithTracing(organizationservice.NewServiceHandler(organizationStore, organizationOptions...))
	orgProvisioner, err := internalservice.NewOrgProvisionerWithInitialMappings(
		catalogSvc,
		labelSyncMappingSvc,
		cfg.Organizations.InitialLabelSyncMappingsFile,
		log,
	)
	if err != nil {
		return nil, fmt.Errorf("creating organization provisioner: %w", err)
	}

	svc := service.NewService(ctx, cfg, imageBuilderStore, catalogSvc, repositorySvc, eventsSvc, queueProducer, kvStore, log)
	return &Server{
		log:               log,
		cfg:               cfg,
		imageBuilderStore: imageBuilderStore,
		db:                db,
		catalogSvc:        catalogSvc,
		organizationSvc:   organizationSvc,
		orgProvisioner:    orgProvisioner,
		authProviderStore: authProviderStore,
		eventsSvc:         eventsSvc,
		kvStore:           kvStore,
		queuesProvider:    queuesProvider,
		service:           svc,
	}, nil
}

var ibCommon = ibconvert.NewCommonConverter()

func oapiErrorHandler(w http.ResponseWriter, message string, statusCode int) {
	domainStatus := ibdomain.Status{
		Code:    int32(statusCode), // #nosec G115 -- safe: HTTP status codes fit in int32
		Message: fmt.Sprintf("API Error: %s", message),
		Reason:  http.StatusText(statusCode),
		Status:  "Failure",
	}
	apiStatus := ibCommon.StatusFromDomain(domainStatus)
	resp, err := json.Marshal(apiStatus)
	if err != nil {
		http.Error(w, message, statusCode)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(resp)
}

// Run starts the ImageBuilder API server
func (s *Server) Run(ctx context.Context) error {
	s.log.Println("Initializing ImageBuilder API server")

	// Load OpenAPI spec for request validation
	cachedSwagger, err := api.GetSpec()
	if err != nil {
		return fmt.Errorf("failed loading swagger spec: %w", err)
	}
	// GetSpec hands back one cached spec shared by every caller, so skip
	// server name validation on our own copy rather than mutating theirs.
	swagger := *cachedSwagger
	swagger.Servers = nil

	oapiOpts := oapimiddleware.Options{
		ErrorHandler: oapiErrorHandler,
	}

	// Create auth provider service for dynamic provider loading
	// Wrap with tracing to ensure GORM operations have proper tracing context
	authProviderService := authproviderservice.WrapWithTracing(authproviderservice.NewServiceHandler(s.authProviderStore, s.eventsSvc, s.log))

	// Initialize auth (same as api_server)
	authN, err := auth.InitMultiAuth(s.cfg, s.log, authProviderService)
	if err != nil {
		return fmt.Errorf("failed initializing auth: %w", err)
	}
	s.authN = authN

	// Create error channel to capture critical startup failures from background goroutines
	authErrCh := make(chan error, 1)

	// Start auth provider loader
	go func() {
		if err := authN.Start(ctx); err != nil {
			select {
			case authErrCh <- fmt.Errorf("auth provider loader failed: %w", err):
			default:
				// Channel full, error already sent
			}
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

	// Create identity mapping middleware (same as api_server)
	identityMapper := internalservice.NewIdentityMapper(s.organizationSvc, s.orgProvisioner, s.log)
	identityMapper.Start()
	defer identityMapper.Stop()
	identityMappingMiddleware := fcmiddleware.NewIdentityMappingMiddleware(identityMapper, s.log)

	// Create organization extraction and validation middleware
	orgMiddleware := fcmiddleware.ExtractAndValidateOrg(fcmiddleware.QueryOrgIDExtractor, s.log)
	userAgentMiddleware := fcmiddleware.UserAgentLogger(s.log)

	authMiddlewares := []func(http.Handler) http.Handler{
		auth.CreateAuthNMiddleware(s.authN, s.log),
		identityMappingMiddleware.MapIdentityToDB,
		orgMiddleware,
		auth.CreateAuthZMiddleware(s.authZ, s.log),
	}

	// General middleware stack for all route groups
	// Request size limits should come before logging to prevent DoS attacks from filling logs
	router.Use(
		middleware.RequestSize(int64(s.cfg.ImageBuilderService.HttpMaxRequestSize)),
		fcmiddleware.RequestSizeLimiter(s.cfg.ImageBuilderService.HttpMaxUrlLength, s.cfg.ImageBuilderService.HttpMaxNumHeaders),
		fcmiddleware.SecurityHeaders,
		fcmiddleware.ContentSecurityPolicy(fcmiddleware.StrictCSP),
		fcmiddleware.RequestID,
		fcmiddleware.AddEventMetadataToCtx,
		middleware.Logger,
		middleware.Recoverer,
		userAgentMiddleware,
	)

	// Create version negotiator with v1alpha1 as default (imagebuilder resources are v1alpha1)
	negotiator := versioning.NewNegotiator(versioning.V1Alpha1, server.MetadataResolver)

	// Create transport handler that implements ServerInterface
	transportHandler := transport.NewTransportHandler(s.service, s.log)

	// Create v1alpha1 OpenAPI middleware
	v1alpha1OapiMiddleware := oapimiddleware.OapiRequestValidatorWithOptions(&swagger, &oapiOpts)

	// Create v1alpha1 router with OpenAPI validation and auth
	routerV1Alpha1 := versioning.NewRouter(versioning.RouterConfig{
		Middlewares: []versioning.Middleware{v1alpha1OapiMiddleware},
		RegisterRoutes: func(r chi.Router) {
			server.HandlerWithOptions(transportHandler, server.ChiServerOptions{
				BaseRouter: r,
				ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
					oapiErrorHandler(w, err.Error(), http.StatusBadRequest)
				},
			})
		},
	})

	// Create negotiated router with version-specific sub-routers
	negotiatedRouter, err := versioning.NewNegotiatedRouter(
		negotiator.NegotiateMiddleware,
		map[versioning.Version]chi.Router{
			versioning.V1Alpha1: routerV1Alpha1,
		},
		versioning.V1Alpha1,
	)
	if err != nil {
		return fmt.Errorf("failed to create negotiated router: %w", err)
	}

	// API routes with version negotiation and auth
	router.Group(func(r chi.Router) {
		r.Use(authMiddlewares...)

		// Add rate limiting if configured
		if s.cfg.ImageBuilderService.RateLimit != nil && s.cfg.ImageBuilderService.RateLimit.Enabled {
			trustedProxies := s.cfg.ImageBuilderService.RateLimit.TrustedProxies
			requests := 300
			window := time.Minute
			if s.cfg.ImageBuilderService.RateLimit.Requests > 0 {
				requests = s.cfg.ImageBuilderService.RateLimit.Requests
			}
			if s.cfg.ImageBuilderService.RateLimit.Window > 0 {
				window = time.Duration(s.cfg.ImageBuilderService.RateLimit.Window)
			}
			fcmiddleware.InstallRateLimiter(r, fcmiddleware.RateLimitOptions{
				Requests:       requests,
				Window:         window,
				Message:        "Rate limit exceeded, please try again later",
				TrustedProxies: trustedProxies,
			})
		}

		// Mount the negotiated router for all API routes
		r.Mount("/", negotiatedRouter)
	})

	// Health check endpoints (bypass OpenAPI + auth)
	router.Group(func(r chi.Router) {
		if s.cfg.ImageBuilderService.HealthChecks != nil && s.cfg.ImageBuilderService.HealthChecks.Enabled {
			hc := s.cfg.ImageBuilderService.HealthChecks
			r.Get(hc.LivenessPath, s.handleLiveness)
			r.Get(hc.ReadinessPath, s.handleReadiness)
		}
	})

	handler := otelhttp.NewHandler(router, "imagebuilder-api")

	srv := &http.Server{
		Addr:              s.cfg.ImageBuilderService.Address,
		Handler:           handler,
		ReadTimeout:       time.Duration(s.cfg.ImageBuilderService.HttpReadTimeout),
		ReadHeaderTimeout: time.Duration(s.cfg.ImageBuilderService.HttpReadHeaderTimeout),
		WriteTimeout:      time.Duration(s.cfg.ImageBuilderService.HttpWriteTimeout),
		IdleTimeout:       time.Duration(s.cfg.ImageBuilderService.HttpIdleTimeout),
	}

	go func() {
		select {
		case <-ctx.Done():
			s.log.Println("Shutdown signal received:", ctx.Err())
		case err := <-authErrCh:
			s.log.Errorf("Auth failure during operation, initiating shutdown: %v", err)
		}

		ctxTimeout, cancel := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
		defer cancel()

		srv.SetKeepAlivesEnabled(false)
		_ = srv.Shutdown(ctxTimeout)
		s.kvStore.Close()
		s.queuesProvider.Stop()
		s.queuesProvider.Wait()
	}()

	// Check for early auth startup failures before starting HTTP server
	select {
	case err := <-authErrCh:
		s.log.Errorf("Critical auth startup failure: %v", err)
		return err
	case <-ctx.Done():
		return ctx.Err()
	default:
		// No errors, continue with server startup
	}

	// Create TLS listener if certificates are configured
	var listener net.Listener
	if s.cfg.ImageBuilderService.TLSCertFile != "" && s.cfg.ImageBuilderService.TLSKeyFile != "" {
		tlsConfig, err := s.createTLSConfig()
		if err != nil {
			return fmt.Errorf("failed to create TLS config: %w", err)
		}
		listener, err = tls.Listen("tcp", s.cfg.ImageBuilderService.Address, tlsConfig)
		if err != nil {
			return fmt.Errorf("failed to create TLS listener: %w", err)
		}
		s.log.Printf("Listening on %s with TLS...", listener.Addr().String())
	} else {
		var err error
		listener, err = net.Listen("tcp", s.cfg.ImageBuilderService.Address)
		if err != nil {
			return err
		}
		s.log.Printf("Listening on %s (no TLS)...", listener.Addr().String())
	}

	if err := srv.Serve(listener); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

func (s *Server) createTLSConfig() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(s.cfg.ImageBuilderService.TLSCertFile, s.cfg.ImageBuilderService.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS certificate: %w", err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}

	return tlsConfig, nil
}

func (s *Server) handleLiveness(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (s *Server) handleReadiness(w http.ResponseWriter, r *http.Request) {
	if err := s.imageBuilderStore.Ping(); err != nil {
		s.log.Errorf("Readiness check failed - database: %v", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("Database not ready"))
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// Service returns the aggregate Service for use in handlers
func (s *Server) Service() service.Service {
	return s.service
}
