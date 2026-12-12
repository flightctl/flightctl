package nvidia

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/updatercatalog"
	"github.com/stretchr/testify/require"
)

func TestCatalogAcceptsNVIDIAReleaseSchemas(t *testing.T) {
	for _, name := range []string{"request", "result", "checkpoint", "observation", "config"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("schemas", "v1", name+".json"))
			require.NoError(t, err)
			require.NoError(t, updatercatalog.ValidateSchema(updatercatalog.SchemaDocument{
				Bytes: string(data), Digest: firmwarepolicy.Hash(data),
			}))
		})
	}
}
