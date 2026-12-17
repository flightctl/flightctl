package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// OsGuardComponentName identifies this command as the source of the events
// and queue messages its writes produce.
const OsGuardComponentName = "flightctl-migrate-os-guards"

// OsGuardServices are the service-side dependencies one rollback needs.
type OsGuardServices struct {
	Fleet      fleetservice.Service
	Checkpoint checkpointservice.Service
}

// OsGuardServicesFactory opens those services from the service configuration.
// The command's composition root supplies it, so that store wiring stays out
// of the client package.
type OsGuardServicesFactory func(ctx context.Context, cfg *config.Config, log *logrus.Logger) (*OsGuardServices, func(), error)

// MigrateOsGuardsOptions configures a service-side rollback of fleet template
// OS-mode guards.
type MigrateOsGuardsOptions struct {
	ServiceConfig string
	OrgID         string
	OperationID   string
	Undo          bool
	ToLiteral     bool
	Verify        bool
	DryRun        bool
	PageSize      int32
	BatchSize     int
	TimeBudget    time.Duration
	MaxPolls      int

	orgID    uuid.UUID
	target   packagemode.OsGuardTarget
	services OsGuardServicesFactory
}

func DefaultMigrateOsGuardsOptions(services OsGuardServicesFactory) *MigrateOsGuardsOptions {
	return &MigrateOsGuardsOptions{
		services:      services,
		ServiceConfig: config.ConfigFile(),
		PageSize:      config.DefaultPackageModeTemplateMigrationPageSize,
		BatchSize:     config.DefaultPackageModeTemplateMigrationBatchSize,
		TimeBudget:    config.DefaultPackageModeTemplateMigrationTimeBudget,
	}
}

func NewCmdMigrateOsGuards(services OsGuardServicesFactory) *cobra.Command {
	o := DefaultMigrateOsGuardsOptions(services)
	cmd := &cobra.Command{
		Use:   "os-guards [--undo | --to-literal] --org-id ID",
		Short: "Roll back OS-mode guards in fleet templates.",
		Long: "Roll back the OS-mode guards the fleet template migration added.\n\n" +
			"--undo rewrites each call to the OS-mode helper function into an\n" +
			"equivalent inline condition that selects the same devices, for a\n" +
			"renderer that does not provide the helper. The fleet template stays\n" +
			"conditional.\n\n" +
			"--to-literal removes a recognized OS-mode guard entirely, restoring the\n" +
			"image every device received before the guard was added. It only unwraps\n" +
			"a guard this tool recognizes; anything else is reported and left alone.\n\n" +
			"--verify performs a fresh read-only scan of every fleet and reports\n" +
			"whether the organization is at the requested form. It reads the fleets\n" +
			"themselves rather than the record of a previous run, and exits non-zero\n" +
			"unless every fleet satisfies the target and the whole listing was read.\n\n" +
			"--dry-run classifies and reports without writing anything.\n\n" +
			"This command acts directly on the service's datastores using the service\n" +
			"configuration. Quiesce the forward migration and every other writer of\n" +
			"fleet templates before running it; see the rollback runbook.",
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

func (o *MigrateOsGuardsOptions) Bind(fs *pflag.FlagSet) {
	fs.StringVar(&o.ServiceConfig, "service-config", o.ServiceConfig, "Path to the service configuration file.")
	fs.StringVar(&o.OrgID, "org-id", o.OrgID, "Organization to act on. Required; this command never acts on more than one organization.")
	fs.StringVar(&o.OperationID, "operation-id", o.OperationID, "Name for this rollback. Re-running with the same value resumes it; a new value starts a fresh one.")
	fs.BoolVar(&o.Undo, "undo", o.Undo, "Rewrite OS-mode helper calls into an equivalent inline condition.")
	fs.BoolVar(&o.ToLiteral, "to-literal", o.ToLiteral, "Remove recognized OS-mode guards, restoring the unguarded image.")
	fs.BoolVar(&o.Verify, "verify", o.Verify, "Scan every fleet read-only and report whether it is at the requested form.")
	fs.BoolVar(&o.DryRun, "dry-run", o.DryRun, "Report what would change without writing anything.")
	fs.Int32Var(&o.PageSize, "page-size", o.PageSize, "How many fleets to read at a time.")
	fs.IntVar(&o.BatchSize, "batch-size", o.BatchSize, "How many fleets may be written in one poll, bounding the rollouts a rollback triggers.")
	fs.DurationVar(&o.TimeBudget, "time-budget", o.TimeBudget, "Wall-clock budget for one poll.")
	fs.IntVar(&o.MaxPolls, "max-polls", o.MaxPolls, "Safety bound on how many polls one invocation performs. Zero uses the built-in bound.")
}

func (o *MigrateOsGuardsOptions) Validate() error {
	switch {
	case o.Undo && o.ToLiteral:
		return fmt.Errorf("specify only one of --undo and --to-literal")
	case o.Undo:
		o.target = packagemode.OsGuardTargetPredicate
	case o.ToLiteral:
		o.target = packagemode.OsGuardTargetLiteral
	default:
		return fmt.Errorf("specify --undo or --to-literal to name the form to rewrite to")
	}

	if o.Verify && o.DryRun {
		return fmt.Errorf("--verify is already read-only; do not combine it with --dry-run")
	}
	if o.OrgID == "" {
		return fmt.Errorf("--org-id is required")
	}
	parsed, err := uuid.Parse(o.OrgID)
	if err != nil {
		return fmt.Errorf("--org-id must be a UUID: %w", err)
	}
	o.orgID = parsed

	if !o.Verify && o.OperationID == "" {
		return fmt.Errorf("--operation-id is required so a rollback can be resumed without replaying an earlier one")
	}
	if o.PageSize < 1 || o.PageSize > config.MaxPackageModeTemplateMigrationPageSize {
		return fmt.Errorf("--page-size must be between 1 and %d", config.MaxPackageModeTemplateMigrationPageSize)
	}
	if o.BatchSize < 1 {
		return fmt.Errorf("--batch-size must be at least 1")
	}
	if o.TimeBudget <= 0 {
		return fmt.Errorf("--time-budget must be greater than 0")
	}
	if o.services == nil {
		return fmt.Errorf("this build cannot open the service datastores")
	}
	return nil
}

func (o *MigrateOsGuardsOptions) Run(ctx context.Context, out io.Writer) error {
	cfg, err := config.LoadOrGenerate(o.ServiceConfig)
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

	if o.Verify {
		return o.runVerify(ctx, out, services.Fleet)
	}
	return o.runRewrite(ctx, out, logger, services)
}

func (o *MigrateOsGuardsOptions) runVerify(ctx context.Context, out io.Writer, fleetSvc fleetservice.Service) error {
	report := packagemode.VerifyOsGuards(ctx, fleetSvc, o.orgID, o.target, o.PageSize)

	fmt.Fprintf(out, "Verifying organization %s against the %s form.\n", o.orgID, o.target)
	fmt.Fprintf(out, "Fleets scanned: %d\n", report.Scanned)
	for _, syntax := range sortedSyntaxes(report.Counts) {
		fmt.Fprintf(out, "  %-16s %d\n", syntax.String()+":", report.Counts[syntax])
	}
	printOsGuardBlockers(out, "Fleets not at the target", report.Blockers)

	if report.Err != nil {
		return fmt.Errorf("the scan did not complete, so nothing is verified: %w", report.Err)
	}
	if !report.Clean() {
		return fmt.Errorf("%d fleet(s) are not at the %s form", len(report.Blockers), o.target)
	}
	fmt.Fprintf(out, "\nEvery fleet is at the %s form.\n", o.target)
	return nil
}

func (o *MigrateOsGuardsOptions) runRewrite(ctx context.Context, out io.Writer, logger *logrus.Logger, services *OsGuardServices) error {
	task, err := packagemode.NewPackageModeFleetTemplateMigrationTask(services.Fleet, services.Checkpoint, packagemode.PackageModeTemplateMigrationConfig{
		PageSize:      o.PageSize,
		BatchSize:     o.BatchSize,
		TimeBudget:    o.TimeBudget,
		DryRun:        o.DryRun,
		Reverse:       true,
		ReverseTarget: o.target,
		OperationID:   o.OperationID,
	}, logger)
	if err != nil {
		return err
	}

	what := "Rolling back"
	if o.DryRun {
		what = "Previewing a rollback of"
	}
	fmt.Fprintf(out, "%s organization %s to the %s form as operation %q.\n", what, o.orgID, o.target, o.OperationID)

	summary, runErr := task.RunToCompletion(ctx, o.orgID, o.MaxPolls)
	fmt.Fprintf(out, "Polls: %d\n", summary.Polls)
	fmt.Fprintf(out, "Fleets rewritten: %d\n", summary.Transformed)
	printOsGuardBlockers(out, "Fleets left unchanged", summary.Blocked)
	printOsGuardBlockers(out, "Fleets left to their repository", summary.Deferred)
	if len(summary.Retrying) > 0 {
		fmt.Fprintf(out, "\nFleets still owing a retry: %d\n", len(summary.Retrying))
	}

	if runErr != nil {
		return runErr
	}
	if !summary.Complete {
		return fmt.Errorf("the rollback did not complete")
	}
	if len(summary.Blocked) > 0 || len(summary.Deferred) > 0 {
		return fmt.Errorf("the rollback finished but %d fleet(s) still need attention", len(summary.Blocked)+len(summary.Deferred))
	}
	fmt.Fprintln(out, "\nRollback complete.")
	return nil
}

func printOsGuardBlockers(out io.Writer, heading string, blockers []packagemode.OsGuardBlocker) {
	if len(blockers) == 0 {
		return
	}
	fmt.Fprintf(out, "\n%s (%d):\n", heading, len(blockers))
	for _, blocker := range blockers {
		fmt.Fprintf(out, "  %s", blocker.Name)
		if blocker.Owner != "" {
			fmt.Fprintf(out, " (owned by %s)", blocker.Owner)
		}
		if blocker.Reason != "" {
			fmt.Fprintf(out, ": %s", blocker.Reason)
		}
		fmt.Fprintln(out)
	}
}

func sortedSyntaxes(counts map[packagemode.OsGuardSyntax]int) []packagemode.OsGuardSyntax {
	syntaxes := make([]packagemode.OsGuardSyntax, 0, len(counts))
	for syntax := range counts {
		syntaxes = append(syntaxes, syntax)
	}
	sort.Slice(syntaxes, func(i, j int) bool { return syntaxes[i] < syntaxes[j] })
	return syntaxes
}

// osGuardContext attributes the events a rollback produces to this command.
func osGuardContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, consts.EventSourceComponentCtxKey, OsGuardComponentName)
	return context.WithValue(ctx, consts.EventActorCtxKey, "service:"+OsGuardComponentName)
}
