package firmwarecatalog

import (
	"io/fs"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/firmware"
	catalog "github.com/flightctl/flightctl/internal/service/updatercatalog"
)

func NewOrin(schemas fs.FS) (catalog.AdministratorConfig, error) {
	cfg, err := New()
	if err != nil {
		return cfg, err
	}
	release := &cfg.Releases[0]
	release.Name = "nvidia-orin-fixture"
	release.Dependencies = []catalog.RuntimeDependency{}
	release.Access.Prepare = &catalog.AccessGrant{}
	release.Limits.MaxRequestBytes = 16 << 10
	release.Limits.MaxMemoryBytes = 128 << 20
	release.Limits.MaxProcesses = 32
	release.GUIDPaths = []string{"resources[].targetGuid"}
	release.TemplatablePaths = []string{"resources[].targetGuid"}
	release.ReferencePaths = []catalog.ReferencePath{
		{Path: "releases[].artifact.source.repository", Kind: firmware.FirmwareReferenceArtifact},
		{Path: "overlays[].artifact.source.repository", Kind: firmware.FirmwareReferenceArtifact},
		{Path: "overlays[].signature.source.repository", Kind: firmware.FirmwareReferenceSignature},
	}
	for _, item := range []struct {
		filename string
		schema   *catalog.SchemaDocument
	}{
		{"config.json", &release.Schemas.Config},
		{"request.json", &release.Schemas.Request},
		{"result.json", &release.Schemas.Result},
		{"observation.json", &release.Schemas.Observation},
		{"checkpoint.json", &release.Schemas.Checkpoint},
	} {
		data, err := fs.ReadFile(schemas, item.filename)
		if err != nil {
			return cfg, err
		}
		*item.schema = catalog.SchemaDocument{Bytes: string(data), Digest: policy.Hash(data)}
	}
	return cfg, nil
}
