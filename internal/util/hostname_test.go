package util

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceHostnamePrefix(t *testing.T) {
	tests := []struct {
		name        string
		hostname    string
		prefix      string
		replacement string
		want        string
		wantFound   bool
	}{
		{
			name:        "When the prefix is the first label it should replace the label",
			hostname:    "api.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "remote-access.example.com",
			wantFound:   true,
		},
		{
			name:        "When the prefix starts a single-level hostname it should keep the rest of the label",
			hostname:    "api-rhem.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "remote-access-rhem.example.com",
			wantFound:   true,
		},
		{
			name:        "When the prefix contains a hyphen it should replace the whole prefix",
			hostname:    "agent-api-rhem.example.com",
			prefix:      "agent-api",
			replacement: "agent-remote-access",
			want:        "agent-remote-access-rhem.example.com",
			wantFound:   true,
		},
		{
			name:        "When a longer prefix shares the start of the label it should not match",
			hostname:    "agent-api.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "agent-api.example.com",
		},
		{
			name:        "When the label only starts with the prefix characters it should not match",
			hostname:    "apiserver.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "apiserver.example.com",
		},
		{
			name:        "When the hostname has no prefix at all it should return it unchanged",
			hostname:    "edge.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "edge.example.com",
		},
		{
			name:        "When the hostname is the prefix alone it should not match",
			hostname:    "api",
			prefix:      "api",
			replacement: "remote-access",
			want:        "api",
		},
		{
			name:        "When the hostname is empty it should return it unchanged",
			hostname:    "",
			prefix:      "api",
			replacement: "remote-access",
			want:        "",
		},
		{
			name:        "When the prefix appears later in the hostname it should not match",
			hostname:    "edge.api.example.com",
			prefix:      "api",
			replacement: "remote-access",
			want:        "edge.api.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := ReplaceHostnamePrefix(tt.hostname, tt.prefix, tt.replacement)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantFound, found)
		})
	}
}
