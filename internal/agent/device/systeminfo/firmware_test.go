package systeminfo

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestReadFirmwareHostInfo(t *testing.T) {
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	write := func(path, value string) {
		t.Helper()
		require.NoError(t, rw.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, rw.WriteFile(path, []byte(value), 0644))
	}
	write("/sys/firmware/devicetree/base/compatible", "vendor,carrier\x00nvidia,tegra234\x00")
	write("/sys/class/dmi/id/board_name", "carrier\n")
	write("/sys/class/dmi/id/product_sku", "sku\n")
	write("/sys/class/dmi/id/bios_version", "36.5.2-gcid-46426093 07/16/2026\n")
	write("/proc/sys/kernel/osrelease", "6.12.0\n")
	write(osReleasePath, "ID=rhel\nVERSION_ID=\"9.8\"\n")
	write(bootIDPath, "boot-one\n")

	manager := NewManager(log.NewPrefixLogger("test"), nil, rw, root, nil, nil, util.Duration(time.Second), 0)
	got, err := manager.ReadFirmwareHostInfo(context.Background())
	require.NoError(t, err)
	require.Equal(t, FirmwareHostInfo{
		BootID: "boot-one", BoardCompatible: []string{"vendor,carrier", "nvidia,tegra234"},
		Carrier: "carrier", SKU: "sku", OSID: "rhel", OSVersion: "9.8",
		KernelRelease: "6.12.0", FirmwareBuild: "36.5.2-gcid-46426093 07/16/2026",
	}, got)

	write(bootIDPath, "boot-two\n")
	write("/sys/firmware/devicetree/base/compatible", "vendor,carrier\x00\x00")
	got, err = manager.ReadFirmwareHostInfo(context.Background())
	require.Error(t, err)
	require.Equal(t, "boot-two", got.BootID)
	require.Empty(t, got.BoardCompatible)

	write("/sys/firmware/devicetree/base/compatible", "vendor,carrier")
	_, err = manager.ReadFirmwareHostInfo(context.Background())
	require.ErrorContains(t, err, "invalid device-tree compatible list")

	write("/sys/firmware/devicetree/base/compatible", "vendor,carrier\x00")
	write(osReleasePath, "ID=rhel\nID=other\n")
	_, err = manager.ReadFirmwareHostInfo(context.Background())
	require.ErrorContains(t, err, "conflicting OS identity")

	write(osReleasePath, strings.Repeat("a", 16*1024+1))
	_, err = manager.ReadFirmwareHostInfo(context.Background())
	require.ErrorContains(t, err, "file exceeds read limit")

	write(bootIDPath, " ")
	_, err = manager.ReadFirmwareHostInfo(context.Background())
	require.ErrorContains(t, err, "boot identity unavailable")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = manager.ReadFirmwareHostInfo(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
