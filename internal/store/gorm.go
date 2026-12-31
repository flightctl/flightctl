package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/plugin/opentelemetry/tracing"
	"gorm.io/plugin/prometheus"
)

// InitDB opens the configured database as the application user.
func InitDB(cfg *config.Config, log *logrus.Logger, opts ...InitOption) (*gorm.DB, error) {
	return initDBWithUser(cfg, log, cfg.Database.User, cfg.Database.Password, opts)
}

// InitMigrationDB opens the configured database as the migration user.
func InitMigrationDB(cfg *config.Config, log *logrus.Logger, opts ...InitOption) (*gorm.DB, error) {
	return initDBWithUser(cfg, log, cfg.Database.MigrationUser, cfg.Database.MigrationPassword, opts)
}

// InitOption changes how InitDB and InitMigrationDB open a database. The services use none.
type InitOption func(*initOptions)

type initOptions struct {
	withoutMetricsServer bool
	connect              func(dsn string) (*sql.DB, error)
	gormConfig           gorm.Config
}

// WithoutMetricsServer does not export connection metrics. The metrics server listens on a fixed
// port and is never stopped, so it suits only a process that opens one database.
func WithoutMetricsServer() InitOption {
	return func(o *initOptions) { o.withoutMetricsServer = true }
}

// WithConnect uses the connections that connect returns for the connection string of the
// configured database, instead of opening new ones.
func WithConnect(connect func(dsn string) (*sql.DB, error)) InitOption {
	return func(o *initOptions) { o.connect = connect }
}

// WithSchemasOf shares the model schemas that db has parsed, or parses later. Nothing else of db
// is shared.
func WithSchemasOf(db *gorm.DB) InitOption {
	// Copying the whole Config is the only way to share the schema cache, which is unexported.
	// gorm.Open always creates new callbacks.
	shared := *db.Config
	shared.ClauseBuilders = nil
	shared.ConnPool = nil
	shared.Dialector = nil
	shared.Plugins = nil
	return func(o *initOptions) { o.gormConfig = shared }
}

// CheckHealth verifies database connectivity and basic read capability. It depends only on
// *gorm.DB, not on any per-resource store, so composition roots that no longer construct the
// monolithic Store can still perform a DB health check.
func CheckHealth(ctx context.Context, db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database not initialized")
	}
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("db handle error: %w", err)
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		return fmt.Errorf("db ping error: %w", err)
	}
	var one int
	if err := db.WithContext(ctx).Raw("SELECT 1").Scan(&one).Error; err != nil {
		return fmt.Errorf("db simple query error: %w", err)
	}
	return nil
}

// DBHealthChecker adapts CheckHealth to the api_server.HealthChecker interface without
// requiring a full Store.
type DBHealthChecker struct {
	DB *gorm.DB
}

func (h *DBHealthChecker) CheckHealth(ctx context.Context) error {
	return CheckHealth(ctx, h.DB)
}

func initDBWithUser(cfg *config.Config, log *logrus.Logger, user string, password domain.SecureString, options []InitOption) (*gorm.DB, error) {
	var opts initOptions
	for _, option := range options {
		option(&opts)
	}
	var dia gorm.Dialector

	if cfg.Database.Type != "pgsql" {
		errString := fmt.Sprintf("failed to connect database %s: only PostgreSQL is supported", cfg.Database.Type)
		log.Error(errString)
		return nil, errors.New(errString)
	}
	dsn := createDSN(cfg, user, password)
	baseDia := postgres.Open(dsn)
	if opts.connect != nil {
		conn, err := opts.connect(dsn)
		if err != nil {
			return nil, fmt.Errorf("failed to connect database: %w", err)
		}
		baseDia = postgres.New(postgres.Config{Conn: conn})
	}

	// Wrap the dialector to intercept error translation
	// postgres.Open returns *postgres.Dialector (pointer type)
	if pgDialector, ok := baseDia.(*postgres.Dialector); ok {
		dia = &constraintAwareDialector{Dialector: *pgDialector}
		log.Debug("Successfully wrapped postgres dialector with constraint-aware translator")
	} else {
		// Fallback if not postgres dialector (shouldn't happen)
		log.Warningf("Could not wrap dialector (type: %T), using default", baseDia)
		dia = baseDia
	}

	newLogger := logger.New(
		log,
		logger.Config{
			SlowThreshold:             time.Second, // Slow SQL threshold
			LogLevel:                  logger.Warn, // Log level
			IgnoreRecordNotFoundError: true,        // Ignore ErrRecordNotFound error for logger
			ParameterizedQueries:      true,        // Don't include params in the SQL log
			Colorful:                  false,       // Disable color
		},
	)

	// TranslateError: true will use our wrapped dialector's Translate method
	gormConfig := opts.gormConfig
	gormConfig.Logger = newLogger
	gormConfig.TranslateError = true
	newDB, err := gorm.Open(dia, &gormConfig)
	if err != nil {
		log.Errorf("failed to connect database: %v", err)
		return nil, fmt.Errorf("failed to connect database: %w", err)
	}

	// Get sql.DB early so we can close it on error
	sqlDB, err := newDB.DB()
	if err != nil {
		log.Errorf("failed to get underlying sql.DB: %v", err)
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}

	if err := RegisterExplicitKeyGuard(newDB); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("failed to register explicit key guard: %w", err)
	}

	if !opts.withoutMetricsServer {
		// TODO: Make exposing DB metrics optional
		err = newDB.Use(prometheus.New(prometheus.Config{
			DBName:          cfg.Database.Name,
			RefreshInterval: 5,
			StartServer:     true,
			HTTPServerPort:  15691,
		}))

		if err != nil {
			sqlDB.Close()
			log.Errorf("Failed to register prometheus exporter: %v", err)
			return nil, fmt.Errorf("failed to register prometheus exporter: %w", err)
		}
	}

	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetMaxOpenConns(100)

	var serverVersion string
	if res := newDB.Raw("SHOW server_version").Scan(&serverVersion); res.Error != nil {
		log.Warningf("could not read PostgreSQL version (continuing): %v", res.Error)
	} else {
		log.Debugf("PostgreSQL server_version: %s", serverVersion)
	}

	if cfg.Tracing != nil && cfg.Tracing.Enabled {
		if err = newDB.Use(NewTraceContextEnforcer()); err != nil {
			sqlDB.Close()
			log.Errorf("failed to register OpenTelemetry GORM plugin: %v", err)
			return nil, fmt.Errorf("failed to register OpenTelemetry GORM plugin: %w", err)
		}
	}

	traceOpts := []tracing.Option{
		tracing.WithoutMetrics(),
	}

	if value := os.Getenv("GORM_TRACE_INCLUDE_QUERY_VARIABLES"); value == "" {
		traceOpts = append(traceOpts, tracing.WithoutQueryVariables())
	}

	if err = newDB.Use(tracing.NewPlugin(traceOpts...)); err != nil {
		sqlDB.Close()
		log.Errorf("failed to register OpenTelemetry GORM plugin: %v", err)
		return nil, fmt.Errorf("failed to register OpenTelemetry GORM plugin: %w", err)
	}

	// Register encryption plugin if encryption is initialized
	if encryption.GlobalManager() != nil {
		if err = newDB.Use(encryption.NewPlugin(encryption.GlobalManager(), model.EncryptionHandlers())); err != nil {
			sqlDB.Close()
			log.Errorf("failed to register encryption plugin: %v", err)
			return nil, fmt.Errorf("failed to register encryption plugin: %w", err)
		}
	}

	return newDB, nil
}

func createDSN(cfg *config.Config, user string, password domain.SecureString) string {
	dsn := fmt.Sprintf("host=%s user=%s password=%s port=%d",
		cfg.Database.Hostname,
		user,
		password.Value(),
		cfg.Database.Port,
	)
	if cfg.Database.Name != "" {
		dsn = fmt.Sprintf("%s dbname=%s", dsn, cfg.Database.Name)
	}

	// Add SSL parameters if they are configured
	if cfg.Database.SSLMode != "" {
		dsn = fmt.Sprintf("%s sslmode=%s", dsn, cfg.Database.SSLMode)
	}
	if cfg.Database.SSLCert != "" {
		dsn = fmt.Sprintf("%s sslcert=%s", dsn, cfg.Database.SSLCert)
	}
	if cfg.Database.SSLKey != "" {
		dsn = fmt.Sprintf("%s sslkey=%s", dsn, cfg.Database.SSLKey)
	}
	if cfg.Database.SSLRootCert != "" {
		dsn = fmt.Sprintf("%s sslrootcert=%s", dsn, cfg.Database.SSLRootCert)
	}

	return dsn
}

type bypassSpanCheckKey struct{}

// WithBypassSpanCheck returns a child context that disables span enforcement.
func WithBypassSpanCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassSpanCheckKey{}, true)
}

type traceContextEnforcer struct{}

func NewTraceContextEnforcer() gorm.Plugin {
	return &traceContextEnforcer{}
}

func (p *traceContextEnforcer) Name() string {
	return "traceContextEnforcer"
}

func (p *traceContextEnforcer) Initialize(db *gorm.DB) error {
	// Enforce context before each core DB operation
	if err := db.Callback().Query().Before("gorm:query").Register("traceContextEnforcer:query", p.enforce()); err != nil {
		return err
	}
	if err := db.Callback().Create().Before("gorm:create").Register("traceContextEnforcer:create", p.enforce()); err != nil {
		return err
	}
	if err := db.Callback().Update().Before("gorm:update").Register("traceContextEnforcer:update", p.enforce()); err != nil {
		return err
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register("traceContextEnforcer:delete", p.enforce()); err != nil {
		return err
	}
	if err := db.Callback().Row().Before("gorm:row").Register("traceContextEnforcer:row", p.enforce()); err != nil {
		return err
	}
	if err := db.Callback().Raw().Before("gorm:raw").Register("traceContextEnforcer:raw", p.enforce()); err != nil {
		return err
	}
	return nil
}

func (p *traceContextEnforcer) enforce() func(tx *gorm.DB) {
	return func(tx *gorm.DB) {
		ctx := tx.Statement.Context
		if !isBypassSpanCheck(ctx) {
			span := trace.SpanFromContext(ctx)
			if !span.SpanContext().IsValid() {
				msg := "missing tracing span in GORM context"
				if value := os.Getenv("GORM_TRACE_ENFORCE_FATAL"); value != "" {
					debug.PrintStack()
					log.Fatalln(msg)
				} else {
					tx.Logger.Error(ctx, msg)
					_ = tx.AddError(errors.New(msg))
				}
			}
		}
	}
}

func isBypassSpanCheck(ctx context.Context) bool {
	val := ctx.Value(bypassSpanCheckKey{})
	bypass, _ := val.(bool)
	return bypass
}

const (
	EnrollmentPolicyCredentialFK           = "enrollment_approval_policy_credential_fk"
	EnrollmentPolicyCredentialBindingCheck = "enrollment_approval_policy_certificate_name_check"
)

func IsEnrollmentPolicyCredentialFKViolation(err error) bool {
	var violation *pgconn.PgError
	return errors.As(err, &violation) && violation.Code == "23503" && violation.ConstraintName == EnrollmentPolicyCredentialFK
}

// constraintAwareDialector wraps postgres.Dialector to intercept error translation
// By embedding postgres.Dialector, all its methods are promoted to constraintAwareDialector
// We only override Translate() to check for specific constraints
type constraintAwareDialector struct {
	postgres.Dialector
}

// Verify at compile-time that constraintAwareDialector implements gorm.Dialector
var _ gorm.Dialector = (*constraintAwareDialector)(nil)

// Translate intercepts PostgreSQL errors to check for specific error codes and constraints
func (d *constraintAwareDialector) Translate(err error) error {
	if pgErr, ok := err.(*pgconn.PgError); ok {
		// Check for unsupported Unicode escape sequence (e.g., null bytes in JSONB)
		if pgErr.Code == "22P05" {
			return flterrors.ErrUnsupportedUnicode
		}

		// Keep the named policy FK for the caller: insert and delete
		// violations have different meanings at the resource boundary.
		if IsEnrollmentPolicyCredentialFKViolation(pgErr) {
			return err
		}
		if pgErr.Code == "23514" && pgErr.ConstraintName == EnrollmentPolicyCredentialBindingCheck {
			return errors.Join(flterrors.ErrImmutableCertificateBinding, err)
		}

		// Check for specific authprovider constraints BEFORE default translation
		switch pgErr.ConstraintName {
		case ConstraintAuthProviderOIDCUnique:
			return flterrors.ErrDuplicateOIDCProvider
		case ConstraintAuthProviderOAuth2Unique:
			return flterrors.ErrDuplicateOAuth2Provider
		case ConstraintDeltaStorageTargetUnique:
			return flterrors.ErrDuplicateDeltaStorageTarget
		}
	}

	// Fall back to default postgres dialector translation for all other errors
	return d.Dialector.Translate(err)
}
