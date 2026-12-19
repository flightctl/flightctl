package device

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpdateStagePredicate(t *testing.T) {
	tests := []struct {
		name     string
		stage    string
		wantArgs int
		wantSQL  string
		wantErr  bool
	}{
		{name: "When Staged is selected it should match the ready reason", stage: "Staged", wantArgs: 1, wantSQL: "devices.status @> ?::jsonb"},
		{name: "When Rebooting is selected it should require reported direction support", stage: "Rebooting", wantArgs: 2, wantSQL: "devices.status @> ?::jsonb"},
		{name: "When Unavailable is selected it should exclude every supported stage", stage: "Unavailable", wantArgs: 6, wantSQL: "NOT ("},
		{name: "When an invalid stage is selected it should reject it", stage: "invalid", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			predicate, args, err := updateStagePredicate(tc.stage)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Contains(t, predicate, tc.wantSQL)
			require.Len(t, args, tc.wantArgs)
			require.Equal(t, tc.wantArgs, strings.Count(predicate, "?"), "raw SQL must not contain extra GORM bind placeholders")
			if tc.stage == "Rebooting" {
				require.Contains(t, args[0], `"reason":"Rebooting"`)
				require.JSONEq(t, `{"systemInfo":{"rebootDirectionSupported":true}}`, args[1].(string))
			}
		})
	}
}
