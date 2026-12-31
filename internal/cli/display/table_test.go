package display

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	apiv1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestRepositoryTableSeedOrigin(t *testing.T) {
	makeRepo := func(name, registry string, seeded bool) api.Repository {
		repo := api.Repository{Metadata: api.ObjectMeta{Name: &name}}
		if seeded {
			repo.Metadata.Annotations = &map[string]string{"flightctl.io/installation-seed": registry}
		}
		require.NoError(t, repo.Spec.FromOciRepoSpec(api.OciRepoSpec{Type: api.OciRepoSpecTypeOci, Registry: registry}))
		return repo
	}
	redHat := makeRepo("installation-registry-redhat-io", "registry.redhat.io", true)
	mirror := makeRepo("installation-registry-mirror", "mirror.example.com:5000", true)
	ordinary := makeRepo("installation-registry-other", "registry.redhat.io", false)
	for _, tc := range []struct {
		name    string
		options FormatOptions
		data    any
		origins []string
	}{
		{
			name:    "When listing repositories it should distinguish only marked rows",
			data:    &apiclient.ListRepositoriesResponse{JSON200: &api.RepositoryList{Items: []api.Repository{redHat, mirror, ordinary}}},
			origins: []string{"Installation seed", "Installation seed", NoneString},
		},
		{
			name:    "When getting a marked repository it should show seed origin",
			options: FormatOptions{Name: *mirror.Metadata.Name},
			data:    &apiclient.GetRepositoryResponse{JSON200: &mirror},
			origins: []string{"Installation seed"},
		},
		{
			name:    "When getting an ordinary repository it should leave seed origin unset",
			options: FormatOptions{Name: *ordinary.Metadata.Name},
			data:    &apiclient.GetRepositoryResponse{JSON200: &ordinary},
			origins: []string{NoneString},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			tc.options.Kind = api.RepositoryKind
			tc.options.Writer = &output
			require.NoError(t, NewFormatter("").Format(tc.data, tc.options))
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			require.Len(t, lines, len(tc.origins)+1)
			require.True(t, strings.HasSuffix(strings.TrimSpace(lines[0]), "ORIGIN"), "header: %s", lines[0])
			for i, origin := range tc.origins {
				require.True(t, strings.HasSuffix(strings.TrimSpace(lines[i+1]), "\t"+origin), "row: %s", lines[i+1])
			}
		})
	}
}

func TestParentConnectionTable(t *testing.T) {
	now := time.Now()
	connection := api.ParentConnection{
		State:          api.ParentConnectionStateConnected,
		InstanceId:     lo.ToPtr("instance-1"),
		DisplayName:    lo.ToPtr("child"),
		ParentUrl:      lo.ToPtr("https://parent:7445"),
		LastReportTime: &now,
		Organizations: []api.ParentConnectionOrganization{
			{Id: "org-a", DisplayName: "Org A", Status: "Reported"},
		},
		RefusedItemCount: 1,
		RefusedItems: []api.ParentConnectionRefusedItem{
			{Fingerprint: "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", Name: "edge-1", Organization: "org-a", Reason: "NotGranted", NextTryTime: &now},
		},
	}
	var output bytes.Buffer
	options := FormatOptions{Kind: "parentconnection", Writer: &output}

	require.NoError(t, NewFormatter("").Format(&apiclient.GetParentConnectionResponse{JSON200: &connection}, options))

	rendered := output.String()
	require.Contains(t, rendered, "STATE")
	require.Contains(t, rendered, "Connected")
	require.Contains(t, rendered, "instance-1")
	require.Contains(t, rendered, "child")
	require.Contains(t, rendered, "https://parent:7445")
	require.Contains(t, rendered, "Org A")
	require.Contains(t, rendered, "Reported")
	require.Contains(t, rendered, "REFUSED ITEMS")
	require.Contains(t, rendered, "FINGERPRINT")
	require.Contains(t, rendered, "NEXT RETRY")
	require.Contains(t, rendered, "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f")
	require.Contains(t, rendered, "edge-1")
	require.Contains(t, rendered, "NotGranted")
}

func TestEnrollmentApprovalPolicyTableDispatch(t *testing.T) {
	policy := api.EnrollmentApprovalPolicy{Metadata: api.ObjectMeta{Name: lo.ToPtr("west")}, Spec: api.EnrollmentApprovalPolicySpec{CertificateName: "credential", ApprovalLimit: lo.ToPtr(int32(10))}, Status: &api.EnrollmentApprovalPolicyStatus{EnrollmentCount: 3}}
	for _, wide := range []bool{false, true} {
		for _, single := range []bool{false, true} {
			var output bytes.Buffer
			options := FormatOptions{Kind: api.EnrollmentApprovalPolicyKind, Writer: &output}
			var response any = &apiclient.ListEnrollmentApprovalPoliciesResponse{JSON200: &api.EnrollmentApprovalPolicyList{Items: []api.EnrollmentApprovalPolicy{policy}}}
			if single {
				options.Name = "west"
				response = &apiclient.GetEnrollmentApprovalPolicyResponse{JSON200: &policy}
			}
			require.NoError(t, (&TableFormatter{wide: wide}).Format(response, options))
			require.Contains(t, output.String(), "west")
			require.Contains(t, output.String(), "ENROLLMENTS")
			require.Contains(t, output.String(), "3/10")
		}
	}
	var output bytes.Buffer
	require.NoError(t, (&TableFormatter{}).Format(&apiclient.ListEnrollmentApprovalPoliciesResponse{JSON200: &api.EnrollmentApprovalPolicyList{}}, FormatOptions{Kind: api.EnrollmentApprovalPolicyKind, Writer: &output}))
}

func TestEnrollmentApprovalPolicyTableCountAndLimit(t *testing.T) {
	policies := []api.EnrollmentApprovalPolicy{
		{Metadata: api.ObjectMeta{Name: lo.ToPtr("limited")}, Spec: api.EnrollmentApprovalPolicySpec{ApprovalLimit: lo.ToPtr(int32(10))}, Status: &api.EnrollmentApprovalPolicyStatus{EnrollmentCount: 3}},
		{Metadata: api.ObjectMeta{Name: lo.ToPtr("unlimited")}, Status: &api.EnrollmentApprovalPolicyStatus{EnrollmentCount: 3}},
		{Metadata: api.ObjectMeta{Name: lo.ToPtr("zero")}, Spec: api.EnrollmentApprovalPolicySpec{ApprovalLimit: lo.ToPtr(int32(0))}},
		{Metadata: api.ObjectMeta{Name: lo.ToPtr("lowered")}, Spec: api.EnrollmentApprovalPolicySpec{ApprovalLimit: lo.ToPtr(int32(0))}, Status: &api.EnrollmentApprovalPolicyStatus{EnrollmentCount: 3}},
		{Metadata: api.ObjectMeta{Name: lo.ToPtr("lifetime")}, Status: &api.EnrollmentApprovalPolicyStatus{EnrollmentCount: math.MaxInt64}},
	}
	list := api.EnrollmentApprovalPolicyList{Items: policies}
	var output bytes.Buffer
	options := FormatOptions{Kind: api.EnrollmentApprovalPolicyKind, Writer: &output}
	require.NoError(t, NewFormatter("").Format(&apiclient.ListEnrollmentApprovalPoliciesResponse{JSON200: &list}, options))
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, len(policies)+1)
	want := []string{"3/10", "3/∞", "0/0", "3/0", "9223372036854775807/∞"}
	for i, limit := range want {
		cells := strings.Fields(lines[i+1])
		require.NotEmpty(t, cells)
		require.Equal(t, limit, cells[len(cells)-1])
	}

	for _, format := range []OutputFormat{JSONFormat, YAMLFormat} {
		t.Run(string(format), func(t *testing.T) {
			output.Reset()
			require.NoError(t, NewFormatter(format).Format(list, options))
			var decoded api.EnrollmentApprovalPolicyList
			switch format {
			case JSONFormat:
				require.NoError(t, json.Unmarshal(output.Bytes(), &decoded))
			case YAMLFormat:
				require.NoError(t, yaml.Unmarshal(output.Bytes(), &decoded))
			}
			require.Equal(t, list, decoded)
		})
	}
}

// lineContaining returns the first line of output that contains the given
// substring, or "" if none does. Used to assert on a specific row of a
// multi-section tabwriter table without depending on exact column padding.
func lineContaining(output, substr string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	return ""
}

// newTestWriter creates a tabwriter backed by a bytes.Buffer for test output
// capture. Space padchar produces output where byte positions match display
// positions, making column-level cell extraction straightforward.
func newTestWriter(buf *bytes.Buffer) *tabwriter.Writer {
	return tabwriter.NewWriter(buf, 0, 8, 1, ' ', 0)
}

// extractColumnCells parses tabwriter-formatted table output and returns the
// trimmed cell value of the named column for each data row. Column boundaries
// are determined from the header line so assertions bind to a specific column
// position, not just any substring in the row.
//
// Offsets are counted in runes, not bytes, because tabwriter pads cells by
// rune count. Slicing by byte would cut a multi-byte character (such as the
// ellipsis used for truncated cells) in half and yield invalid UTF-8.
func extractColumnCells(t *testing.T, output, column string) []string {
	t.Helper()

	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "table output must have header + data rows")

	header := []rune(lines[0])
	colRunes := []rune(column)
	colStart := runeIndex(header, colRunes)
	require.NotEqual(t, -1, colStart, "column %q not found in header", column)

	// Determine the end of this column's cell region: skip past the column
	// name in the header then past any padding until the next header word,
	// which marks the start of the next column. If nothing follows, the
	// column extends to end of line.
	colEnd := len(header)
	for i := colStart + len(colRunes); i < len(header); i++ {
		if header[i] != '\t' && header[i] != ' ' {
			colEnd = i
			break
		}
	}

	var cells []string
	for _, rawLine := range lines[1:] {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		line := []rune(rawLine)
		if colStart >= len(line) {
			cells = append(cells, "")
			continue
		}
		end := colEnd
		if end > len(line) {
			end = len(line)
		}
		cells = append(cells, strings.TrimSpace(string(line[colStart:end])))
	}
	return cells
}

// runeIndex returns the index of the first occurrence of needle in haystack,
// counted in runes, or -1 when absent.
func runeIndex(haystack, needle []rune) int {
	if len(needle) == 0 {
		return 0
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return i
		}
	}
	return -1
}

func TestPrintCSRTableShowsRevocation(t *testing.T) {
	cert := []byte("cert")
	approved := []api.Condition{{
		Type:   api.ConditionTypeCertificateSigningRequestApproved,
		Status: api.ConditionStatusTrue,
	}}
	csr := func(name string) api.CertificateSigningRequest {
		return api.CertificateSigningRequest{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     api.CertificateSigningRequestSpec{SignerName: "flightctl.io/enrollment"},
			Status: &api.CertificateSigningRequestStatus{
				Certificate: &cert,
				Conditions:  approved,
			},
		}
	}
	revoked := csr("revoked-credential")
	revoked.Status.Revocation = &api.EnrollmentCertificateRevocation{Reason: "credential compromised"}
	list := api.CertificateSigningRequestList{Items: []api.CertificateSigningRequest{csr("active-credential"), revoked}}

	var output bytes.Buffer
	w := newTestWriter(&output)
	require.NoError(t, (&TableFormatter{}).printCSRTable(w, list.Items...))
	require.NoError(t, w.Flush())

	activeLine := lineContaining(output.String(), "active-credential")
	require.True(t, strings.HasSuffix(strings.TrimSpace(activeLine), "Approved,Issued"), activeLine)
	revokedLine := lineContaining(output.String(), "revoked-credential")
	require.True(t, strings.HasSuffix(strings.TrimSpace(revokedLine), "Approved,Issued,Revoked"), revokedLine)
}

func TestPrintDevicesTableUpdateStage(t *testing.T) {
	tests := []struct {
		name, updated, reason, agentVersion, want string
		conditionStatus                           api.ConditionStatus
		directionSupported                        *bool
	}{
		{"When preparing it should show Downloading", "Updating", "Preparing", "1.4.0", "Updating (Downloading)", api.ConditionStatusTrue, nil},
		{"When ready it should show Staged", "Updating", "ReadyToUpdate", "1.5.0", "Updating (Staged)", api.ConditionStatusTrue, nil},
		{"When applying it should show Applying", "Updating", "ApplyingUpdate", "1.5.0", "Updating (Applying)", api.ConditionStatusTrue, nil},
		{"When a stable agent reports direction it should show Rebooting", "Updating", "Rebooting", "v1.5.0", "Updating (Rebooting)", api.ConditionStatusTrue, new(true)},
		{"When a release candidate reports direction it should show Rebooting", "Updating", "Rebooting", "v1.5.0-rc1", "Updating (Rebooting)", api.ConditionStatusTrue, new(true)},
		{"When an older agent omits direction it should show unavailable detail", "Updating", "Rebooting", "1.4.9", "Updating (Stage unavailable)", api.ConditionStatusTrue, nil},
		{"When a development agent reports direction it should show Rebooting", "Updating", "Rebooting", "1.5.0-dev", "Updating (Rebooting)", api.ConditionStatusTrue, new(true)},
		{"When a stable agent omits direction it should show unavailable detail", "Updating", "Rebooting", "v1.5.0", "Updating (Stage unavailable)", api.ConditionStatusTrue, nil},
		{"When direction is false it should show unavailable detail", "Updating", "Rebooting", "v1.5.0", "Updating (Stage unavailable)", api.ConditionStatusTrue, new(false)},
		{"When rollback reboots it should show Rolling back", "Updating", "RollingBack", "1.5.0", "Updating (Rolling back)", api.ConditionStatusTrue, nil},
		{"When the reason is unknown it should show unavailable detail", "Updating", "Other", "1.5.0", "Updating (Stage unavailable)", api.ConditionStatusTrue, nil},
		{"When the condition is not active it should show unavailable detail", "Updating", "Preparing", "1.5.0", "Updating (Stage unavailable)", api.ConditionStatusFalse, nil},
		{"When an update fails it should show no active stage", "OutOfDate", "Error", "1.5.0", "OutOfDate", api.ConditionStatusFalse, nil},
		{"When disconnected it should show no active stage", "Unknown", "RollingBack", "1.5.0", "Unknown", api.ConditionStatusTrue, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := "device"
			info := "update failed; rollback completed"
			device := api.Device{Metadata: api.ObjectMeta{Name: &name}, Status: &api.DeviceStatus{
				Updated:    api.DeviceUpdatedStatus{Status: api.DeviceUpdatedStatusType(tt.updated), Info: &info},
				SystemInfo: api.DeviceSystemInfo{AgentVersion: tt.agentVersion, RebootDirectionSupported: tt.directionSupported},
				Conditions: []api.Condition{{Type: api.ConditionTypeDeviceUpdating, Status: tt.conditionStatus, Reason: tt.reason}},
			}}
			var buf bytes.Buffer
			writer := newTestWriter(&buf)
			require.NoError(t, (&TableFormatter{}).printDevicesTable(writer, false, device))
			require.NoError(t, writer.Flush())
			require.Contains(t, lineContaining(buf.String(), name), tt.want)
			require.Equal(t, info, *device.Status.Updated.Info)
		})
	}
}

func TestPrintDevicesTableSystemInfoColumn(t *testing.T) {
	deviceName := "test-device-001"

	tests := []struct {
		name           string
		wide           bool
		device         api.Device
		wantSystemInfo string
	}{
		{
			name: "When device has systemInfoStatus it should show system info status in SYSTEM INFO column",
			device: api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName},
				Status: &api.DeviceStatus{
					Summary:             api.DeviceSummaryStatus{Status: "Online"},
					Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
					ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
					SystemInfoStatus: &api.DeviceSystemInfoStatus{
						Summary: api.DeviceSystemInfoSummaryStatus{
							Status: api.SystemInfoSummaryStatusHealthy,
						},
						Statuses: api.DeviceSystemInfoStatuses{
							SystemInfo: map[string]api.SystemInfoSourceStatus{},
							CustomInfo: map[string]api.SystemInfoSourceStatus{},
						},
					},
				},
			},
			wantSystemInfo: "Healthy",
		},
		{
			name: "When device has nil systemInfoStatus it should show Unknown for SYSTEM INFO column",
			device: api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName},
				Status: &api.DeviceStatus{
					Summary:             api.DeviceSummaryStatus{Status: "Online"},
					Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
					ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
				},
			},
			wantSystemInfo: "Unknown",
		},
		{
			name: "When device status is nil it should show Unknown for SYSTEM INFO column",
			device: api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName},
			},
			wantSystemInfo: "Unknown",
		},
		{
			name: "When systemInfoStatus summary is Degraded it should show Degraded in SYSTEM INFO column",
			device: api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName},
				Status: &api.DeviceStatus{
					Summary:             api.DeviceSummaryStatus{Status: "Online"},
					Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
					ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
					SystemInfoStatus: &api.DeviceSystemInfoStatus{
						Summary: api.DeviceSystemInfoSummaryStatus{
							Status: api.SystemInfoSummaryStatusDegraded,
						},
						Statuses: api.DeviceSystemInfoStatuses{
							SystemInfo: map[string]api.SystemInfoSourceStatus{},
							CustomInfo: map[string]api.SystemInfoSourceStatus{},
						},
					},
				},
			},
			wantSystemInfo: "Degraded",
		},
		{
			name: "When systemInfoStatus summary is Error it should show Error in SYSTEM INFO column",
			device: api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName},
				Status: &api.DeviceStatus{
					Summary:             api.DeviceSummaryStatus{Status: "Online"},
					Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
					ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
					SystemInfoStatus: &api.DeviceSystemInfoStatus{
						Summary: api.DeviceSystemInfoSummaryStatus{
							Status: api.SystemInfoSummaryStatusError,
						},
						Statuses: api.DeviceSystemInfoStatuses{
							SystemInfo: map[string]api.SystemInfoSourceStatus{},
							CustomInfo: map[string]api.SystemInfoSourceStatus{},
						},
					},
				},
			},
			wantSystemInfo: "Error",
		},
		{
			name: "When wide mode is enabled it should include SYSTEM INFO column alongside LABELS",
			wide: true,
			device: api.Device{
				Metadata: api.ObjectMeta{
					Name:   &deviceName,
					Labels: &map[string]string{"alias": "dev1", "env": "prod"},
				},
				Status: &api.DeviceStatus{
					Summary:             api.DeviceSummaryStatus{Status: "Online"},
					Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
					ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
					SystemInfoStatus: &api.DeviceSystemInfoStatus{
						Summary: api.DeviceSystemInfoSummaryStatus{
							Status: api.SystemInfoSummaryStatusHealthy,
						},
						Statuses: api.DeviceSystemInfoStatuses{
							SystemInfo: map[string]api.SystemInfoSourceStatus{},
							CustomInfo: map[string]api.SystemInfoSourceStatus{},
						},
					},
				},
			},
			wantSystemInfo: "Healthy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := newTestWriter(&buf)
			f := &TableFormatter{}

			err := f.printDevicesTable(w, tt.wide, tt.device)
			require.NoError(t, err)

			err = w.Flush()
			require.NoError(t, err)

			output := buf.String()

			// Verify the SYSTEM INFO header exists.
			require.Contains(t, output, "SYSTEM INFO")

			// Extract and verify the SYSTEM INFO column cell value
			// specifically, ensuring the assertion binds to this column
			// and not another (e.g. APPLICATIONS) that might share the
			// same value.
			cells := extractColumnCells(t, output, "SYSTEM INFO")
			require.Len(t, cells, 1, "expected exactly one data row")
			require.Equal(t, tt.wantSystemInfo, cells[0],
				"SYSTEM INFO column should contain %q", tt.wantSystemInfo)

			if tt.wide {
				require.Contains(t, output, "LABELS",
					"wide mode should include LABELS header")
			}
		})
	}
}

func TestPrintDevicesTableMultipleDevicesSystemInfo(t *testing.T) {
	deviceA := "device-healthy"
	deviceB := "device-degraded"

	devA := api.Device{
		Metadata: api.ObjectMeta{Name: &deviceA},
		Status: &api.DeviceStatus{
			Summary:             api.DeviceSummaryStatus{Status: "Online"},
			Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
			ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
			SystemInfoStatus: &api.DeviceSystemInfoStatus{
				Summary: api.DeviceSystemInfoSummaryStatus{
					Status: api.SystemInfoSummaryStatusHealthy,
				},
				Statuses: api.DeviceSystemInfoStatuses{
					SystemInfo: map[string]api.SystemInfoSourceStatus{},
					CustomInfo: map[string]api.SystemInfoSourceStatus{},
				},
			},
		},
	}

	devB := api.Device{
		Metadata: api.ObjectMeta{Name: &deviceB},
		Status: &api.DeviceStatus{
			Summary:             api.DeviceSummaryStatus{Status: "Online"},
			Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
			ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
			SystemInfoStatus: &api.DeviceSystemInfoStatus{
				Summary: api.DeviceSystemInfoSummaryStatus{
					Status: api.SystemInfoSummaryStatusDegraded,
				},
				Statuses: api.DeviceSystemInfoStatuses{
					SystemInfo: map[string]api.SystemInfoSourceStatus{},
					CustomInfo: map[string]api.SystemInfoSourceStatus{},
				},
			},
		},
	}

	var buf bytes.Buffer
	w := newTestWriter(&buf)
	f := &TableFormatter{}

	err := f.printDevicesTable(w, false, devA, devB)
	require.NoError(t, err)

	err = w.Flush()
	require.NoError(t, err)

	output := buf.String()

	// Verify expected headers are present and no internal field names leak.
	for _, h := range []string{"NAME", "ALIAS", "OWNER", "SYSTEM", "UPDATED", "APPLICATIONS", "SYSTEM INFO"} {
		require.Contains(t, output, h, "header %q should be present", h)
	}
	for _, absent := range []string{"SYSTEM INFO STATUS", "SYSTEM INFO SOURCES", "CUSTOM INFO SOURCES"} {
		require.NotContains(t, output, absent,
			"internal field name %q should not appear", absent)
	}

	// Verify each row's SYSTEM INFO cell independently.
	cells := extractColumnCells(t, output, "SYSTEM INFO")
	require.Len(t, cells, 2, "expected two data rows")
	require.Equal(t, "Healthy", cells[0],
		"first device SYSTEM INFO should be Healthy")
	require.Equal(t, "Degraded", cells[1],
		"second device SYSTEM INFO should be Degraded")
}

func TestPrintDevicesTableSystemInfoColumnHeaderPosition(t *testing.T) {
	// Verify SYSTEM INFO header appears after APPLICATIONS in the header row,
	// matching the pattern of other status columns.
	var buf bytes.Buffer
	w := newTestWriter(&buf)
	f := &TableFormatter{}

	deviceName := "pos-check"
	device := api.Device{
		Metadata: api.ObjectMeta{Name: &deviceName},
		Status: &api.DeviceStatus{
			Summary:             api.DeviceSummaryStatus{Status: "Online"},
			Updated:             api.DeviceUpdatedStatus{Status: "UpToDate"},
			ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: "Healthy"},
			SystemInfoStatus: &api.DeviceSystemInfoStatus{
				Summary: api.DeviceSystemInfoSummaryStatus{
					Status: api.SystemInfoSummaryStatusHealthy,
				},
				Statuses: api.DeviceSystemInfoStatuses{
					SystemInfo: map[string]api.SystemInfoSourceStatus{},
					CustomInfo: map[string]api.SystemInfoSourceStatus{},
				},
			},
		},
	}

	err := f.printDevicesTable(w, false, device)
	require.NoError(t, err)

	err = w.Flush()
	require.NoError(t, err)

	output := buf.String()
	lines := strings.Split(output, "\n")
	require.NotEmpty(t, lines)

	header := lines[0]
	appsIdx := strings.Index(header, "APPLICATIONS")
	systemInfoIdx := strings.Index(header, "SYSTEM INFO")

	require.Greater(t, appsIdx, -1, "APPLICATIONS header should be present")
	require.Greater(t, systemInfoIdx, -1, "SYSTEM INFO header should be present")
	require.Greater(t, systemInfoIdx, appsIdx, "SYSTEM INFO should appear after APPLICATIONS")
}

// catalogItemWithFeatures builds a catalog item with a mix of versions: some
// declaring device feature requirements and one declaring none. Used by the
// detail-view tests below.
func catalogItemWithFeatures() apiv1alpha1.CatalogItem {
	name := "redis"
	gpuTrue := apiv1alpha1.DeviceFeatureBooleanTrue
	kvmFalse := apiv1alpha1.DeviceFeatureBooleanFalse
	osImage := api.OsModeImage

	return apiv1alpha1.CatalogItem{
		Metadata: apiv1alpha1.CatalogItemMeta{Name: &name, Catalog: "default"},
		Spec: apiv1alpha1.CatalogItemSpec{
			Type: "application",
			Versions: []apiv1alpha1.CatalogItemVersion{
				// Multiple requirements must collapse onto one row, joined with
				// "; " in the canonical feature order.
				{
					Version: "1.0.0",
					DeviceFeatures: &apiv1alpha1.DeviceFeatures{
						GpuPresent: &gpuTrue,
						OsMode:     &osImage,
					},
				},
				// Known features come first, then additional properties sorted
				// by name.
				{
					Version: "2.0.0",
					DeviceFeatures: &apiv1alpha1.DeviceFeatures{
						KvmEnabled:           &kvmFalse,
						AdditionalProperties: map[string]interface{}{"zzz.custom": "x"},
					},
				},
				// A version with no requirements must still appear, with "<none>".
				{Version: "3.0.0"},
			},
		},
	}
}

func TestPrintCatalogItemsTableDetailShowsFeatureRequirements(t *testing.T) {
	var buf bytes.Buffer
	w := newTestWriter(&buf)
	f := &TableFormatter{}

	// detail=true mirrors the single-item (get catalogitem <name> --catalog ...)
	// path.
	err := f.printCatalogItemsTable(w, false, true, catalogItemWithFeatures())
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	output := buf.String()

	// The dedicated feature-requirements section has NAME / VERSION / FEATURES
	// columns. The NAME column keeps the requirements attributable to a specific
	// catalog item when several are shown.
	require.Contains(t, output, "VERSION", "VERSION header should be present")
	require.Contains(t, output, "FEATURES", "FEATURES header should be present")
	featureHeader := lineContaining(output, "FEATURES")
	require.NotEmpty(t, featureHeader, "feature requirements header row should be present")
	require.Contains(t, featureHeader, "NAME",
		"NAME header should be present in the feature requirements section")

	// One row per version: a version with multiple requirements collapses onto a
	// single line, semicolon-delimited in canonical order. Every row is prefixed
	// with the catalog item name.
	v1 := lineContaining(output, "1.0.0")
	require.NotEmpty(t, v1, "version 1.0.0 row should be present")
	require.Contains(t, v1, "redis", "version 1.0.0 row should include the catalog item name")
	require.Contains(t, v1, "gpu.present=true; os.mode=image",
		"version 1.0.0 should render both requirements on one row, semicolon-delimited")

	// Known features precede additional properties (sorted by name).
	v2 := lineContaining(output, "2.0.0")
	require.NotEmpty(t, v2, "version 2.0.0 row should be present")
	require.Contains(t, v2, "redis", "version 2.0.0 row should include the catalog item name")
	require.Contains(t, v2, "kvm.enabled=false; zzz.custom=x",
		"version 2.0.0 should list known features before additional properties")

	// A version without requirements still appears, showing "<none>" and no "=".
	v3 := lineContaining(output, "3.0.0")
	require.NotEmpty(t, v3, "version 3.0.0 row should be present even without requirements")
	require.Contains(t, v3, "redis", "version 3.0.0 row should include the catalog item name")
	require.Contains(t, v3, "<none>", "version 3.0.0 features cell should be \"<none>\"")
	require.NotContains(t, v3, "=", "version 3.0.0 should declare no key=value requirements")

	// Internal Go field names must not leak into user-facing output.
	for _, absent := range []string{"GpuPresent", "KvmEnabled", "OsMode", "DeviceFeatures"} {
		require.NotContains(t, output, absent, "internal field name %q should not appear", absent)
	}
}

func TestPrintCatalogItemsTableListOmitsFeatureRequirements(t *testing.T) {
	var buf bytes.Buffer
	w := newTestWriter(&buf)
	f := &TableFormatter{}

	// detail=false mirrors the list path (get catalogitems), which must not be
	// cluttered with per-version requirements.
	err := f.printCatalogItemsTable(w, false, false, catalogItemWithFeatures())
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	output := buf.String()
	require.NotContains(t, output, "FEATURES",
		"list view should not render the feature requirements section")
	require.NotContains(t, output, "gpu.present",
		"list view should not render per-version feature requirements")
}

func TestPrintCatalogItemsTableDetailNoFeatureRequirements(t *testing.T) {
	var buf bytes.Buffer
	w := newTestWriter(&buf)
	f := &TableFormatter{}

	name := "nginx"
	item := apiv1alpha1.CatalogItem{
		Metadata: apiv1alpha1.CatalogItemMeta{Name: &name, Catalog: "default"},
		Spec: apiv1alpha1.CatalogItemSpec{
			Type: "application",
			Versions: []apiv1alpha1.CatalogItemVersion{
				{Version: "1.0.0"},
				{Version: "2.0.0"},
			},
		},
	}

	err := f.printCatalogItemsTable(w, false, true, item)
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	output := buf.String()
	require.NotContains(t, output, "FEATURES",
		"when no version declares requirements the section should be omitted entirely")
}

func TestPrintLabelSyncMappingsTable(t *testing.T) {
	name := "map-devices-by-site"

	// An expression comfortably longer than the 50-character column cap.
	longExpression := "device.metadata.labels['site'] + '-' + device.metadata.labels['region'] + '-suffix'"
	require.Greater(t, len([]rune(longExpression)), maxExpressionWidth)

	tests := []struct {
		name           string
		mapping        api.LabelSyncMapping
		wantKey        string
		wantExpression string
		wantReady      string
	}{
		{
			name: "When the mapping is ready it should show the condition status and reason",
			mapping: api.LabelSyncMapping{
				Metadata: api.ObjectMeta{Name: &name},
				Spec: api.LabelSyncMappingSpec{
					Expression:   "device.metadata.labels['site']",
					Key:          lo.ToPtr("flightctl.io/site"),
					ResourceType: api.LabelSyncMappingSpecResourceType("Device"),
				},
				Status: &api.LabelSyncMappingStatus{
					Conditions: &[]api.Condition{{
						Type:   api.ConditionTypeLabelSyncMappingReady,
						Status: api.ConditionStatusTrue,
						Reason: "Success",
					}},
				},
			},
			wantKey:        "flightctl.io/site",
			wantExpression: "device.metadata.labels['site']",
			wantReady:      "True (Success)",
		},
		{
			name: "When the mapping has no status it should show Unknown",
			mapping: api.LabelSyncMapping{
				Metadata: api.ObjectMeta{Name: &name},
				Spec: api.LabelSyncMappingSpec{
					Expression:   "device.metadata.labels['site']",
					Key:          lo.ToPtr("flightctl.io/site"),
					ResourceType: api.LabelSyncMappingSpecResourceType("Device"),
				},
			},
			wantKey:        "flightctl.io/site",
			wantExpression: "device.metadata.labels['site']",
			wantReady:      "Unknown",
		},
		{
			name: "When the mapping is in map mode it should show none for the key",
			mapping: api.LabelSyncMapping{
				Metadata: api.ObjectMeta{Name: &name},
				Spec: api.LabelSyncMappingSpec{
					Expression:   "device.metadata.labels",
					ResourceType: api.LabelSyncMappingSpecResourceType("Device"),
				},
			},
			wantKey:        NoneString,
			wantExpression: "device.metadata.labels",
			wantReady:      "Unknown",
		},
		{
			name: "When the expression exceeds the column width it should be truncated with an ellipsis",
			mapping: api.LabelSyncMapping{
				Metadata: api.ObjectMeta{Name: &name},
				Spec: api.LabelSyncMappingSpec{
					Expression:   longExpression,
					Key:          lo.ToPtr("flightctl.io/site"),
					ResourceType: api.LabelSyncMappingSpecResourceType("Device"),
				},
			},
			wantKey: "flightctl.io/site",
			// 49 characters of the expression plus the ellipsis == 50.
			wantExpression: string([]rune(longExpression)[:maxExpressionWidth-1]) + "…",
			wantReady:      "Unknown",
		},
		{
			name: "When the expression is exactly the column width it should not be truncated",
			mapping: api.LabelSyncMapping{
				Metadata: api.ObjectMeta{Name: &name},
				Spec: api.LabelSyncMappingSpec{
					Expression:   strings.Repeat("a", maxExpressionWidth),
					ResourceType: api.LabelSyncMappingSpecResourceType("Device"),
				},
			},
			wantKey:        NoneString,
			wantExpression: strings.Repeat("a", maxExpressionWidth),
			wantReady:      "Unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			var buf bytes.Buffer
			w := newTestWriter(&buf)
			f := &TableFormatter{}
			require.NoError(f.printLabelSyncMappingsTable(w, tt.mapping))
			require.NoError(w.Flush())

			output := buf.String()
			require.Equal([]string{name}, extractColumnCells(t, output, "NAME"))
			require.Equal([]string{"Device"}, extractColumnCells(t, output, "RESOURCE TYPE"))
			require.Equal([]string{tt.wantKey}, extractColumnCells(t, output, "KEY"))
			require.Equal([]string{tt.wantExpression}, extractColumnCells(t, output, "EXPRESSION"))
			require.LessOrEqual(len([]rune(tt.wantExpression)), maxExpressionWidth)
			// READY is the trailing column, so assert on the end of the data
			// row rather than on fixed header-derived column boundaries.
			require.True(
				strings.HasSuffix(strings.TrimSpace(lineContaining(output, name)), tt.wantReady),
				"expected the data row to end with %q, got %q", tt.wantReady, output,
			)
		})
	}
}

func TestTruncateCell(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		maxLen int
		want   string
	}{
		{
			name:   "When the string is shorter than the limit it should be returned unchanged",
			input:  "short",
			maxLen: 10,
			want:   "short",
		},
		{
			name:   "When the string is exactly the limit it should be returned unchanged",
			input:  "exactly10c",
			maxLen: 10,
			want:   "exactly10c",
		},
		{
			name:   "When the string exceeds the limit it should be cut and get an ellipsis",
			input:  "abcdefghijk",
			maxLen: 10,
			want:   "abcdefghi…",
		},
		{
			name:   "When the limit is zero it should return an empty string",
			input:  "abc",
			maxLen: 0,
			want:   "",
		},
		{
			name:   "When the limit is one it should return just the ellipsis",
			input:  "abc",
			maxLen: 1,
			want:   "…",
		},
		{
			name:   "When the string holds multi-byte characters it should not split a rune",
			input:  "ααααα",
			maxLen: 3,
			want:   "αα…",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			got := truncateCell(tt.input, tt.maxLen)
			require.Equal(tt.want, got)
			require.LessOrEqual(len([]rune(got)), tt.maxLen)
			require.True(utf8.ValidString(got), "truncation must not produce invalid UTF-8")
		})
	}
}
