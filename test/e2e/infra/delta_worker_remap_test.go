package infra

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/containers/image/v5/pkg/sysregistriesv2"
	"github.com/containers/image/v5/types"
	"github.com/stretchr/testify/require"
)

func TestDeltaWorkerOSRegistryRemap(t *testing.T) {
	const registry = "192.0.2.20:5000"
	const private = "192.0.2.20:5002"
	remap, _ := DeltaWorkerRegistryRemapFiles(registry)
	config := filepath.Join(t.TempDir(), "registries.conf")
	require.NoError(t, os.WriteFile(config, []byte(remap), 0600))
	sys := &types.SystemContext{SystemRegistriesConfPath: config, SystemRegistriesConfDirPath: t.TempDir()}
	cases := []struct {
		name, image, location string
	}{
		{name: "When resolving an OS fixture it should use the backing store", image: private + "/" + OSRegistryDeltaPath + "/fixture", location: registry + "/" + OSRegistryDeltaPath},
		{name: "When resolving a similar path it should leave the private endpoint unchanged", image: private + "/" + OSRegistryDeltaPath + "-other/fixture"},
		{name: "When resolving a delta artifact on another port it should leave the endpoint unchanged", image: "192.0.2.20:5500/" + OSRegistryDeltaPath + "/fixture"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapping, err := sysregistriesv2.FindRegistry(sys, tc.image)
			require.NoError(t, err)
			if tc.location == "" {
				require.Nil(t, mapping)
				return
			}
			require.NotNil(t, mapping)
			require.Equal(t, tc.location, mapping.Location)
		})
	}
}
