package main

import (
	"os"
	"path/filepath"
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

func TestResetOsGuardScanMissingConfigFileIsAnError(t *testing.T) {
	// Regression: LoadOrGenerate silently created a config file with default
	// datastore credentials when the path didn't exist. An interactive CLI
	// command must fail fast with a clear error, never generate a config.
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "nonexistent", "config.yaml")

	// Drive through the Cobra command so the full loader path is exercised.
	cmd := NewFlightCtlMigrateCommand(stubOsGuardServices)
	cmd.SetArgs([]string{
		"reset-os-guard-scan",
		"--org-id", "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60",
		"--service-config", missingPath,
	})
	err := cmd.Execute()
	require.Error(t, err, "a missing config file must produce an error")
	require.Contains(t, err.Error(), "reading service configuration",
		"error must identify the config loading step")

	// No file must have been generated.
	_, statErr := os.Stat(missingPath)
	require.True(t, os.IsNotExist(statErr),
		"no config file must be generated for a missing path")

	// Also verify that existing directories are not populated.
	existingDir := filepath.Join(dir, "config.yaml")
	cmd2 := NewFlightCtlMigrateCommand(stubOsGuardServices)
	cmd2.SetArgs([]string{
		"reset-os-guard-scan",
		"--org-id", "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60",
		"--service-config", existingDir,
	})
	err2 := cmd2.Execute()
	require.Error(t, err2)
	_, statErr2 := os.Stat(existingDir)
	require.True(t, os.IsNotExist(statErr2),
		"no config file must be generated in an existing directory")
}

func TestMigrateOsGuardsMissingConfigFileIsAnError(t *testing.T) {
	// Same regression for the migrate os-guards command.
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "nonexistent", "config.yaml")

	cmd := NewFlightCtlMigrateCommand(stubOsGuardServices)
	cmd.SetArgs([]string{
		"os-guards",
		"--org-id", "0a0b4b1c-6a3e-4a5f-9f3a-2b1c3d4e5f60",
		"--undo",
		"--operation-id", "test-op",
		"--service-config", missingPath,
	})
	err := cmd.Execute()
	require.Error(t, err, "a missing config file must produce an error")
	require.Contains(t, err.Error(), "reading service configuration")

	_, statErr := os.Stat(missingPath)
	require.True(t, os.IsNotExist(statErr),
		"no config file must be generated for a missing path")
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
