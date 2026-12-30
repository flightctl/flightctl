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
