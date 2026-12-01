package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResetOsGuardScanValidate(t *testing.T) {
	const org = "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60"

	tests := []struct {
		name     string
		mutate   func(*ResetOsGuardScanOptions)
		services OsGuardServicesFactory
		wantErr  string
	}{
		{
			name:     "When an organization is named it should be accepted",
			mutate:   func(o *ResetOsGuardScanOptions) { o.OrgID = org },
			services: stubOsGuardServices,
		},
		{
			name:     "When no organization is named it should be rejected",
			mutate:   func(o *ResetOsGuardScanOptions) {},
			services: stubOsGuardServices,
			wantErr:  "--org-id is required",
		},
		{
			name:     "When the organization is not a UUID it should be rejected",
			mutate:   func(o *ResetOsGuardScanOptions) { o.OrgID = "all" },
			services: stubOsGuardServices,
			wantErr:  "must be a UUID",
		},
		{
			name:    "When no services factory is available it should be rejected",
			mutate:  func(o *ResetOsGuardScanOptions) { o.OrgID = org },
			wantErr: "service datastores",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := DefaultResetOsGuardScanOptions(tt.services)
			tt.mutate(o)
			err := o.Validate()
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, org, o.orgID.String())
		})
	}
}

func TestMigrateCommandExposesTheScanReset(t *testing.T) {
	cmd := NewFlightCtlMigrateCommand(stubOsGuardServices)
	var found bool
	for _, sub := range cmd.Commands() {
		if sub.Name() == "reset-os-guard-scan" {
			found = true
			require.NotNil(t, sub.Flags().Lookup("org-id"))
		}
	}
	require.True(t, found, "expected a reset-os-guard-scan subcommand")
}
