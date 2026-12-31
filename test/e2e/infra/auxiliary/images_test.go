package auxiliary

import (
	"testing"

	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/stretchr/testify/require"
)

func TestExternalTestImagesAreLocked(t *testing.T) {
	for _, image := range externalTestImages {
		require.NotEmpty(t, containers.ImageSources(image), "%s must be in images.lock", image)
	}
}

func TestExternalImageTarget(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := []struct {
		name, ref, path, marker string
	}{
		{
			name:   "When the image has a tag it should keep it and mark the locked content",
			ref:    "quay.io/flightctl-tests/alpine:v1",
			path:   "flightctl-tests/alpine:v1",
			marker: "flightctl-tests/alpine:locked-0123456789ab",
		},
		{
			name:   "When the image is referenced by digest it should need only one tag",
			ref:    "quay.io/okd/scos-content@" + digest,
			path:   "okd/scos-content:payload-0123456789ab",
			marker: "okd/scos-content:payload-0123456789ab",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, marker := externalImageTarget(tt.ref, digest)
			require.Equal(t, tt.path, path)
			require.Equal(t, tt.marker, marker)
		})
	}
}
