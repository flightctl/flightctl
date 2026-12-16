package firmware

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
)

const acquisitionQualificationDir = "/run/flightctl"
const acquisitionQualificationFile = "firmware-acquisition.json"

// A root-owned qualification record is provisioned by an administrator after
// manual confinement checks on this boot. Missing or stale records hold
// acquisition.
type acquisitionQualification struct {
	APIVersion       string             `json:"apiVersion"`
	Profile          string             `json:"profile"`
	Revision         string             `json:"revision"`
	BootID           string             `json:"bootID"`
	BoardCompatible  string             `json:"boardCompatible"`
	Carrier          string             `json:"carrier"`
	SKU              string             `json:"sku"`
	FirmwareBuild    string             `json:"firmwareBuild"`
	KernelRelease    string             `json:"kernelRelease"`
	ImageDigest      string             `json:"imageDigest"`
	AgentDigest      string             `json:"agentDigest"`
	LauncherDigest   string             `json:"launcherDigest"`
	SystemdDigest    string             `json:"systemdDigest"`
	WorkspaceRoot    string             `json:"workspaceRoot"`
	NetworkQualified bool               `json:"networkQualified"`
	QuotaQualified   bool               `json:"quotaQualified"`
	Updater          acquisitionRelease `json:"updater"`
	Evidence         json.RawMessage    `json:"evidence"`
}

type acquisitionRelease struct {
	Name             string `json:"name"`
	Version          string `json:"version"`
	DescriptorDigest string `json:"descriptorDigest"`
}

type acquisitionHostCheck struct {
	receiver     *firmwarepolicy.Manager
	imageDigest  func(context.Context) (string, error)
	localAccess  func() config.UpdaterAccessPolicy
	agentDigest  string
	launcherHash string
}

type acquisitionReadiness struct {
	qualification acquisitionQualification
	binding       policy.Binding
	descriptor    *policy.ReleaseDescriptor
}

// ConfigureAcquisitionQualification enables assessment of the administrator's
// current-boot qualification record. No profile is built into the agent.
func (m *ReadinessManager) ConfigureAcquisitionQualification(fetcher *Fetcher, imageDigest func(context.Context) (string, error)) {
	if m.arch != "arm64" {
		return
	}
	if _, err := m.readAcquisitionQualification(); err != nil {
		m.warnf("Firmware acquisition qualification is unavailable: %v", err)
		return
	}
	fetcher.receiver.RequirePolicy()
	agentDigest, err := hashAcquisitionBuild(m.rw, "/proc/self/exe")
	if err != nil {
		m.warnf("Firmware acquisition agent digest is unavailable: %v", err)
	}
	launcherDigest, err := hashAcquisitionBuild(m.rw, executer.DefaultPhaseLauncherPath)
	if err != nil {
		m.warnf("Firmware acquisition launcher digest is unavailable: %v", err)
	}
	m.acquisition = &acquisitionHostCheck{
		receiver: fetcher.receiver, imageDigest: imageDigest, localAccess: func() config.UpdaterAccessPolicy { return fetcher.settings.Load().access },
		agentDigest:  agentDigest,
		launcherHash: launcherDigest,
	}
}

// maxAcquisitionExecutableBytes bounds the executable reads used for the
// qualification digests.
const maxAcquisitionExecutableBytes = 1 << 30

func hashAcquisitionBuild(rw fileio.Reader, path string) (string, error) {
	digest, err := rw.HashFile(path, maxAcquisitionExecutableBytes)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return "sha256:" + digest.SHA256, nil
}

func (m *ReadinessManager) readAcquisitionQualification() (acquisitionQualification, error) {
	dir, err := m.rw.OpenAnchor(acquisitionQualificationDir, fileio.DirOptions{Trusted: true})
	if err != nil {
		return acquisitionQualification{}, err
	}
	// Read-only anchor; a close error cannot change the qualification bytes
	// already read through it.
	defer dir.Close()
	entry, err := dir.Lstat(acquisitionQualificationFile)
	if err != nil {
		return acquisitionQualification{}, err
	}
	if entry.UID != 0 || entry.Type != 0 || entry.Perm&0o022 != 0 || entry.Nlink != 1 {
		return acquisitionQualification{}, fmt.Errorf("untrusted acquisition qualification record")
	}
	data, err := dir.ReadFile(acquisitionQualificationFile, 64<<10)
	if err != nil {
		return acquisitionQualification{}, err
	}
	var q acquisitionQualification
	err = jsonv2.Unmarshal(data, &q, jsonv2.RejectUnknownMembers(true))
	return q, err
}

func (q acquisitionQualification) matchesHost(host systeminfo.FirmwareHostInfo) bool {
	return q.APIVersion == "flightctl.io/firmware-acquisition/v1" && q.NetworkQualified && q.QuotaQualified &&
		q.Profile != "" && q.Revision != "" && host.BootID != "" && q.BootID == host.BootID &&
		host.OSID == "rhel" && host.OSVersion == "10.2" && strings.Contains(q.BoardCompatible, "nvidia,") &&
		slices.Contains(host.BoardCompatible, q.BoardCompatible) &&
		q.Carrier != "" && q.Carrier == host.Carrier && q.SKU != "" && q.SKU == host.SKU &&
		q.FirmwareBuild != "" && q.FirmwareBuild == host.FirmwareBuild &&
		q.KernelRelease != "" && q.KernelRelease == host.KernelRelease
}

func (m *ReadinessManager) assessAcquisition(ctx context.Context, host systeminfo.FirmwareHostInfo) *acquisitionReadiness {
	check := m.acquisition
	if check == nil {
		return nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q, err := m.readAcquisitionQualification()
	if err != nil {
		m.warnf("Firmware acquisition qualification is unavailable: %v", err)
		return nil
	}
	if !q.matchesHost(host) {
		return nil
	}
	// systemd can re-execute without a reboot, so the PID 1 digest must be
	// re-read for each assessment instead of using the agent-start snapshot.
	systemdDigest, err := hashAcquisitionBuild(m.rw, "/proc/1/exe")
	if err != nil {
		m.warnf("Firmware acquisition systemd digest is unavailable: %v", err)
		return nil
	}
	if q.AgentDigest == "" || q.AgentDigest != check.agentDigest ||
		q.SystemdDigest == "" || q.SystemdDigest != systemdDigest ||
		q.LauncherDigest == "" || q.LauncherDigest != check.launcherHash {
		return nil
	}
	if err := executer.CheckAcquisitionHost(checkCtx, q.WorkspaceRoot); err != nil {
		m.warnf("Firmware acquisition host check failed: %v", err)
		return nil
	}
	image, err := check.imageDigest(checkCtx)
	if err != nil {
		m.warnf("Firmware acquisition image digest is unavailable: %v", err)
		return nil
	}
	if q.ImageDigest == "" || q.ImageDigest != image {
		return nil
	}
	view, err := check.receiver.Current()
	if err != nil {
		m.warnf("Firmware policy is unavailable: %v", err)
		return nil
	}
	if !check.receiver.IsApproved(q.Updater.Name, q.Updater.Version, q.Updater.DescriptorDigest) {
		return nil
	}
	document, err := policy.Decode(*view)
	if err != nil {
		m.warnf("Firmware policy cannot be decoded: %v", err)
		return nil
	}
	for _, binding := range document.Bindings {
		if binding.Name != q.Updater.Name || binding.Version != q.Updater.Version || binding.DescriptorDigest != q.Updater.DescriptorDigest {
			continue
		}
		d, err := policy.DecodeDescriptor(binding)
		if err != nil {
			m.warnf("Firmware release descriptor for %q cannot be decoded: %v", binding.Name, err)
			continue
		}
		if d.AcquisitionContinuation && d.Protocol == SupportedProtocol &&
			CheckAccess(d.Access, check.localAccess()) == nil && CheckDependencies(d.Dependencies) == nil {
			return &acquisitionReadiness{qualification: q, binding: binding, descriptor: d}
		}
	}
	return nil
}

func (r *acquisitionReadiness) support() *api.FirmwareSupportStatus {
	ready := true
	q, d := r.qualification, r.descriptor
	return &api.FirmwareSupportStatus{
		ApiVersion: 1, AcquisitionReady: &ready, Profile: &q.Profile, ProfileRevision: &q.Revision,
		Updaters: []api.FirmwareSupportedUpdater{{Name: d.Name, Version: d.Version, Protocol: d.Protocol,
			BuildDigest: d.PackageDigest, DescriptorDigest: &q.Updater.DescriptorDigest, SchemaDigest: d.Schemas.Config.Digest}},
	}
}

func (r *acquisitionReadiness) matchesReport(report *api.FirmwareStatus) bool {
	return report != nil && report.BootID == r.qualification.BootID && report.ReportSequence != nil &&
		*report.ReportSequence > 0 && reflect.DeepEqual(report.Support, r.support())
}
