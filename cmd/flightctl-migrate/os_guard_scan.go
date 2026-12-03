package main

import (
	"context"
	"fmt"
	"io"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ResetOsGuardScanOptions configures a reset of one organization's forward
// OS-guard migration state.
type ResetOsGuardScanOptions struct {
	ServiceConfig string
	OrgID         string

	orgID    uuid.UUID
	services OsGuardServicesFactory
}

func DefaultResetOsGuardScanOptions(services OsGuardServicesFactory) *ResetOsGuardScanOptions {
	return &ResetOsGuardScanOptions{
		services:      services,
		ServiceConfig: config.ConfigFile(),
	}
}

func NewCmdResetOsGuardScan(services OsGuardServicesFactory) *cobra.Command {
	o := DefaultResetOsGuardScanOptions(services)
	cmd := &cobra.Command{
		Use:   "reset-os-guard-scan --org-id ID",
		Short: "Let the OS-guard migration scan one organization again.",
		Long: "Return one organization's OS-guard migration to its unstarted state.\n\n" +
			"The migration is one-shot: once it has scanned an organization it does\n" +
			"not look again, so a fleet that first acquires a package-mode device\n" +
			"afterwards is never guarded. Resetting makes the next run scan every\n" +
			"fleet in that organization again. Fleets that are already guarded are\n" +
			"left alone by that scan, so no needless rollout is produced.\n\n" +
			"The reset is idempotent and affects only the live forward state of the\n" +
			"organization you name. A preview, a rollback, and every other\n" +
			"organization are untouched.\n\n" +
			"Quiesce the periodic runner before resetting. A run that is already in\n" +
			"progress writes its own progress over the reset, which leaves the scan\n" +
			"where it was.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			return o.Run(cmd.Context(), cmd.OutOrStdout())
		},
		SilenceUsage: true,
	}
	o.Bind(cmd.Flags())
	return cmd
}

func (o *ResetOsGuardScanOptions) Bind(fs *pflag.FlagSet) {
	fs.StringVar(&o.ServiceConfig, "service-config", o.ServiceConfig, "Path to the service configuration file.")
	fs.StringVar(&o.OrgID, "org-id", o.OrgID, "Organization whose scan state is reset. Required.")
}

func (o *ResetOsGuardScanOptions) Validate() error {
	if o.OrgID == "" {
		return fmt.Errorf("--org-id is required")
	}
	parsed, err := uuid.Parse(o.OrgID)
	if err != nil {
		return fmt.Errorf("--org-id must be a UUID: %w", err)
	}
	o.orgID = parsed
	if o.services == nil {
		return fmt.Errorf("this build cannot open the service datastores")
	}
	return nil
}

func (o *ResetOsGuardScanOptions) Run(ctx context.Context, out io.Writer) error {
	cfg, err := config.NewFromFile(o.ServiceConfig)
	if err != nil {
		return fmt.Errorf("reading service configuration %s: %w", o.ServiceConfig, err)
	}
	logger := log.InitLogs(cfg.Service.LogLevel)
	ctx = osGuardContext(ctx)

	services, closeServices, err := o.services(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeServices()

	if err := packagemode.ResetForwardOsGuardScan(ctx, services.Checkpoint, o.orgID); err != nil {
		return err
	}
	fmt.Fprintf(out, "Organization %s will be scanned again by the next OS-guard migration run.\n", o.orgID)
	return nil
}
