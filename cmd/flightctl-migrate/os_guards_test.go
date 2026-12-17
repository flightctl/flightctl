package main

import (
	"context"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// stubOsGuardServices stands in for the composition root's factory, which is
// not reachable without a configured service.
func stubOsGuardServices(context.Context, *config.Config, *logrus.Logger) (*OsGuardServices, func(), error) {
	return &OsGuardServices{}, func() {}, nil
}

func TestMigrateOsGuardsValidate(t *testing.T) {
	const org = "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60"

	tests := []struct {
		name       string
		mutate     func(*MigrateOsGuardsOptions)
		wantErr    string
		wantTarget packagemode.OsGuardTarget
	}{
		{
			name: "When undo names an organization and an operation it should be accepted",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
				o.OperationID = "op-1"
			},
			wantTarget: packagemode.OsGuardTargetPredicate,
		},
		{
			name: "When rolling back to a literal it should select the literal target",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.ToLiteral = true
				o.OrgID = org
				o.OperationID = "op-1"
			},
			wantTarget: packagemode.OsGuardTargetLiteral,
		},
		{
			name: "When verifying it should not require an operation",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.ToLiteral = true
				o.OrgID = org
				o.Verify = true
			},
			wantTarget: packagemode.OsGuardTargetLiteral,
		},
		{
			name: "When no form is named it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.OrgID = org
				o.OperationID = "op-1"
			},
			wantErr: "--undo or --to-literal",
		},
		{
			name: "When both forms are named it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.ToLiteral = true
				o.OrgID = org
				o.OperationID = "op-1"
			},
			wantErr: "only one of",
		},
		{
			name: "When no organization is named it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OperationID = "op-1"
			},
			wantErr: "--org-id is required",
		},
		{
			name: "When the organization is not a UUID it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = "every-organization"
				o.OperationID = "op-1"
			},
			wantErr: "must be a UUID",
		},
		{
			name: "When a writing run names no operation it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
			},
			wantErr: "--operation-id is required",
		},
		{
			name: "When verify is combined with dry run it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
				o.Verify = true
				o.DryRun = true
			},
			wantErr: "already read-only",
		},
		{
			name: "When the page size is out of range it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
				o.OperationID = "op-1"
				o.PageSize = 0
			},
			wantErr: "--page-size",
		},
		{
			name: "When the batch size is below one it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
				o.OperationID = "op-1"
				o.BatchSize = 0
			},
			wantErr: "--batch-size",
		},
		{
			name: "When the time budget is not positive it should be rejected",
			mutate: func(o *MigrateOsGuardsOptions) {
				o.Undo = true
				o.OrgID = org
				o.OperationID = "op-1"
				o.TimeBudget = 0
			},
			wantErr: "--time-budget",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := DefaultMigrateOsGuardsOptions(stubOsGuardServices)
			tt.mutate(o)
			err := o.Validate()
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantTarget, o.target)
			require.Equal(t, org, o.orgID.String())
		})
	}
}

func TestMigrateOsGuardsDefaultsMatchThePeriodicMigration(t *testing.T) {
	o := DefaultMigrateOsGuardsOptions(stubOsGuardServices)
	require.EqualValues(t, 50, o.PageSize)
	require.Equal(t, 10, o.BatchSize)
	require.Equal(t, 30*time.Second, o.TimeBudget)
	require.False(t, o.Undo)
	require.False(t, o.ToLiteral)
	require.False(t, o.Verify)
	require.False(t, o.DryRun)
}

func TestRootCommandExposesOsGuards(t *testing.T) {
	cmd := NewFlightCtlMigrateCommand(stubOsGuardServices)
	var found bool
	for _, sub := range cmd.Commands() {
		if sub.Name() == "os-guards" {
			found = true
			for _, flag := range []string{"undo", "to-literal", "verify", "dry-run", "org-id", "operation-id"} {
				require.NotNil(t, sub.Flags().Lookup(flag), "expected flag --%s", flag)
			}
		}
	}
	require.True(t, found, "expected an os-guards subcommand")
}

func TestMigrateOsGuardsRejectsAMissingServicesFactory(t *testing.T) {
	o := DefaultMigrateOsGuardsOptions(nil)
	o.Undo = true
	o.OrgID = "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60"
	o.OperationID = "op-1"

	err := o.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "service datastores")
}
