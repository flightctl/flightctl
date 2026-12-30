package auxiliary

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistryUnavailable(t *testing.T) {
	tests := []struct {
		name string
		err  string
		want bool
	}{
		{
			name: "When the registry answers with a server error it should retry",
			err:  `create container: Error response from daemon: {"message":"received unexpected HTTP status: 502 Bad Gateway"}`,
			want: true,
		},
		{
			name: "When the registry limits the pull rate it should retry",
			err:  "toomanyrequests: You have reached your pull rate limit",
			want: true,
		},
		{
			name: "When the image does not exist it should not retry",
			err:  "reading manifest nope in docker.io/prom/prometheus: manifest unknown",
			want: false,
		},
		{
			name: "When the container does not become ready it should not retry",
			err:  "wait until ready: context deadline exceeded",
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, registryUnavailable(errors.New(test.err)))
		})
	}
}
