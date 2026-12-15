package firmware

import (
	"os"
	"path/filepath"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/stretchr/testify/require"
)

func TestAcquisitionQualificationMatchesOneBoot(t *testing.T) {
	host := systeminfo.FirmwareHostInfo{BootID: "boot", Carrier: "carrier", SKU: "sku", FirmwareBuild: "36.4.10",
		OSID: "rhel", OSVersion: "10.2", KernelRelease: "kernel", BoardCompatible: []string{"nvidia,tegra234"}}
	qualified := acquisitionQualification{APIVersion: "flightctl.io/firmware-acquisition/v1", Profile: "orin", Revision: "test-1",
		BootID: host.BootID, BoardCompatible: host.BoardCompatible[0], Carrier: host.Carrier, SKU: host.SKU,
		FirmwareBuild: host.FirmwareBuild, KernelRelease: host.KernelRelease, NetworkQualified: true, QuotaQualified: true}
	for _, tc := range []struct {
		name string
		edit func(*acquisitionQualification)
		want bool
	}{
		{name: "When the qualified facts match the boot it should admit acquisition", want: true},
		{name: "When the host rebooted it should hold", edit: func(q *acquisitionQualification) { q.BootID = "earlier-boot" }},
		{name: "When workspace enforcement is unavailable it should hold", edit: func(q *acquisitionQualification) { q.QuotaQualified = false }},
		{name: "When network enforcement is unavailable it should hold", edit: func(q *acquisitionQualification) { q.NetworkQualified = false }},
		{name: "When a different kernel is running it should hold", edit: func(q *acquisitionQualification) { q.KernelRelease = "earlier-kernel" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := qualified
			if tc.edit != nil {
				tc.edit(&q)
			}
			require.Equal(t, tc.want, q.matchesHost(host))
		})
	}
}

func TestHashAcquisitionBuildReadsThroughFileio(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc", "self"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc", "self", "exe"), []byte("agent"), 0o600))
	reader := fileio.NewReader(fileio.WithReaderRootDir(root))

	digest, err := hashAcquisitionBuild(reader, "/proc/self/exe")
	require.NoError(t, err)
	require.Equal(t, "sha256:d4f0bc5a29de06b510f9aa428f1eedba926012b591fef7a518e776a7c9bd1824", digest)
	missing, err := hashAcquisitionBuild(reader, "/proc/1/exe")
	require.Error(t, err, "a missing executable must hold readiness")
	require.Empty(t, missing)

	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc", "1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc", "1", "exe"), []byte("systemd"), 0o600))
	systemdDigest, err := hashAcquisitionBuild(reader, "/proc/1/exe")
	require.NoError(t, err)
	require.NotEmpty(t, systemdDigest)
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc", "1", "exe"), []byte("reexec-systemd"), 0o600))
	reexecDigest, err := hashAcquisitionBuild(reader, "/proc/1/exe")
	require.NoError(t, err)
	require.NotEqual(t, systemdDigest, reexecDigest, "PID 1 changes must be observed per assessment")
}

func TestAcquisitionAdmissionRequiresAcknowledgedV2Readiness(t *testing.T) {
	readiness := acquisitionReadiness{
		qualification: acquisitionQualification{BootID: "boot", Profile: "orin", Revision: "test-1",
			Updater: acquisitionRelease{DescriptorDigest: policy.Hash([]byte("descriptor"))}},
		descriptor: &policy.ReleaseDescriptor{Name: "nvidia", Version: "1.0.0", Protocol: 1,
			PackageDigest: policy.Hash([]byte("package")), Schemas: policy.SchemaBundle{Config: phaseSchemaFixture(`{}`)}},
	}
	support := readiness.support()
	require.False(t, support.Supported)
	require.True(t, *support.AcquisitionReady)
	sequence := int64(8)
	report := &api.FirmwareStatus{BootID: "boot", ReportSequence: &sequence, Support: support}
	require.True(t, readiness.matchesReport(report))
	report.Support = &api.FirmwareSupportStatus{ApiVersion: 1}
	require.False(t, readiness.matchesReport(report))
	report.Support = support
	report.BootID = "older-boot"
	require.False(t, readiness.matchesReport(report))
	report.BootID = "boot"
	report.ReportSequence = nil
	require.False(t, readiness.matchesReport(report))
}
