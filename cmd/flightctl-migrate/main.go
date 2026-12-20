package main

import (
	"fmt"
	"os"

	"github.com/flightctl/flightctl/pkg/version"
	"github.com/spf13/cobra"
)

func main() {
	command := NewFlightCtlMigrateCommand(newOsGuardServices)
	if err := command.Execute(); err != nil {
		os.Exit(1)
	}
}

// NewFlightCtlMigrateCommand creates the root command, which groups the
// maintenance commands that rewrite stored resources in place.
//
// These commands run against the service's own configuration and datastores
// rather than the public API, so they are available only where that
// configuration is readable. They are administrative tools and live in their
// own binary, like flightctl-backup and flightctl-restore, to keep them out of
// the day-to-day client.
func NewFlightCtlMigrateCommand(osGuards OsGuardServicesFactory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "flightctl-migrate",
		Short: "flightctl-migrate runs service-side maintenance migrations.",
		Long: "flightctl-migrate runs service-side maintenance migrations.\n\n" +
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
	cmd.AddCommand(NewCmdVersion())

	return cmd
}

func NewCmdVersion() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print flightctl-migrate version information.",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "Flight Control Migrate Version: %s\n", version.Get().String())
		},
		SilenceUsage: true,
	}
}
