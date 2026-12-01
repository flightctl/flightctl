package cli

import (
	"github.com/spf13/cobra"
)

// NewCmdMigrate creates the "migrate" parent command, grouping the maintenance
// commands that rewrite stored resources in place.
//
// These commands run against the service's own configuration and datastores
// rather than the public API, so they are available only where that
// configuration is readable. They are administrative tools, not part of the
// day-to-day client workflow.
func NewCmdMigrate(osGuards OsGuardServicesFactory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Run a service-side maintenance migration.",
		Long: "Run a service-side maintenance migration.\n\n" +
			"These commands read the service configuration and act directly on the\n" +
			"service's datastores. Run them on a host where that configuration is\n" +
			"available, in a maintenance window, as described in the rollback runbook.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
		SilenceUsage: true,
	}

	cmd.AddCommand(NewCmdMigrateOsGuards(osGuards))
	cmd.AddCommand(NewCmdResetOsGuardScan(osGuards))

	return cmd
}
