package celruntime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTruncationNotice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		display string
		want    string
	}{
		{
			name:    "When CEL appends a truncation notice it should return the final line",
			display: "ERROR: <input>:1:1: problem\n | source\n | ^\n20 more errors were truncated",
			want:    "20 more errors were truncated",
		},
		{
			name:    "When CEL reports every problem it should return an empty notice",
			display: "ERROR: <input>:1:1: problem\n | source\n | ^",
			want:    "",
		},
		{
			name:    "When the display is empty it should return an empty notice",
			display: "",
			want:    "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, truncationNotice(tc.display))
		})
	}
}
