//go:build linux

package executer

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestAcquisitionWorkspaceQuota(t *testing.T) {
	const scratch = 128 << 20
	quota := acquisitionQuota(17, scratch, 4096)
	require.Equal(t, uint64(scratch/512), quota.BlockHard)
	require.Equal(t, uint64(scratch/4096), quota.InodeHard)
	require.Equal(t, uint64(0), quota.BlockSoft)
	require.Equal(t, uint64(0), quota.InodeSoft)
	require.Equal(t, uintptr(112), unsafe.Sizeof(quota))
	require.Equal(t, uintptr(160), unsafe.Sizeof(xfsQuotaStatus{}))
	require.Equal(t, uintptr(28), unsafe.Sizeof(xfsAttributes{}))
}
