package main

import (
	"os"

	"github.com/flightctl/flightctl/internal/cli"
	"github.com/spf13/cobra"
)

func main() {
	command := NewFlightCtlCommand()
	if err := command.Execute(); err != nil {
		os.Exit(1)
	}
}

func NewFlightCtlCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "flightctl [flags] [options]",
		Short: "flightctl controls the Flight Control fleet management service.",
		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
			os.Exit(1)
		},
	}
	cmd.AddCommand(cli.NewCmdGet())
	cmd.AddCommand(cli.NewCmdApply())
	cmd.AddCommand(cli.NewCmdEdit())
	cmd.AddCommand(cli.NewCmdDelete())
	cmd.AddCommand(cli.NewCmdApprove())
	cmd.AddCommand(cli.NewCmdCancel())
	cmd.AddCommand(cli.NewCmdNewVersion())
	cmd.AddCommand(cli.NewCmdCSRConfig())
	cmd.AddCommand(cli.NewCmdConfig())
	cmd.AddCommand(cli.NewCmdDecommission())
	cmd.AddCommand(cli.NewCmdDeny())
	cmd.AddCommand(cli.NewCmdLogin())
	cmd.AddCommand(cli.NewCmdOverride())
	cmd.AddCommand(cli.NewCmdResume())
	cmd.AddCommand(cli.NewCmdRevoke())
	cmd.AddCommand(cli.NewCmdVersion())
	cmd.AddCommand(cli.NewConsoleCmd())
	cmd.AddCommand(cli.NewCmdCompletion())
	cmd.AddCommand(cli.NewCmdEnrollmentConfig())
	cmd.AddCommand(cli.NewCmdCertificate())
	cmd.AddCommand(cli.NewCmdDownload())
	cmd.AddCommand(cli.NewCmdLogs())
	cmd.AddCommand(cli.NewCmdApp())
	cmd.AddCommand(cli.NewCmdMigrate(newOsGuardServices))

	return cmd
}
