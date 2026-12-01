package main

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/cli"
	"github.com/flightctl/flightctl/internal/config"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// newOsGuardServices builds the services an OS-guard rollback needs directly
// from the service configuration.
//
// The fleet service is the one the API and the periodic migration use, so a
// rollback is validated, versioned and announced exactly as any other fleet
// write is, and the rollouts it produces are the normal ones.
func newOsGuardServices(ctx context.Context, cfg *config.Config, log *logrus.Logger) (*cli.OsGuardServices, func(), error) {
	db, err := store.InitDB(cfg, log)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to the database: %w", err)
	}

	cleanups := []func(){func() {
		sqlDB, err := db.DB()
		if err != nil {
			log.WithError(err).Warn("failed to get database connection for cleanup")
			return
		}
		if err := sqlDB.Close(); err != nil {
			log.WithError(err).Warn("failed to close database connection")
		}
	}}
	closeAll := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	processID := fmt.Sprintf("%s-%s-%s", cli.OsGuardComponentName, util.GetHostname(), uuid.New().String())
	queuesProvider, err := queues.NewRedisProvider(ctx, log, processID, cfg.KV.Hostname, cfg.KV.Port, cfg.KV.Password, queues.DefaultRetryConfig())
	if err != nil {
		closeAll()
		return nil, nil, fmt.Errorf("connecting to the key-value store: %w", err)
	}
	cleanups = append(cleanups, func() {
		queuesProvider.Stop()
		queuesProvider.Wait()
	})

	publisher, err := worker_client.QueuePublisher(ctx, queuesProvider)
	if err != nil {
		closeAll()
		return nil, nil, fmt.Errorf("creating the worker queue publisher: %w", err)
	}
	cleanups = append(cleanups, publisher.Close)

	eventsSvc := events.NewServiceHandler(
		eventstore.NewEventStore(db, log.WithField("pkg", "event-store")),
		worker_client.NewWorkerClient(publisher, log),
		log,
	)
	services := &cli.OsGuardServices{
		Fleet: fleetservice.NewServiceHandler(
			fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store")),
			catalogstore.NewCatalogStore(db, log.WithField("pkg", "catalog-store")),
			eventsSvc,
			log,
		),
		Checkpoint: checkpointservice.NewServiceHandler(
			checkpointstore.NewCheckpointStore(db, log.WithField("pkg", "checkpoint-store")),
		),
	}
	return services, closeAll, nil
}
