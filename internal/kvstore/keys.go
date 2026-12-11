package kvstore

import (
	"crypto/md5" //nolint: gosec
	"crypto/sha256"
	"fmt"

	"github.com/google/uuid"
)

type TemplateVersionKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
}

func (k *TemplateVersionKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/%s/%s/", k.OrgID, k.Fleet, k.TemplateVersion)
}

// DeltaGenerationHintKey identifies a completed delta-generation hint for an
// image pair. The delta worker writes it and device rendering reads it.
type DeltaGenerationHintKey struct {
	OrgID           uuid.UUID
	ImageRepository string
	SourceDigest    string
	TargetDigest    string
}

func (k *DeltaGenerationHintKey) ComposeKey() string {
	return fmt.Sprintf("deltaHint/%s/%s/%s/%s/", k.OrgID, k.ImageRepository, k.SourceDigest, k.TargetDigest)
}

type RepositoryUrlKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	Repository      string
}

func (k *RepositoryUrlKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/%s/%s/repo-url/%s", k.OrgID, k.Fleet, k.TemplateVersion, k.Repository)
}

type GitRevisionKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	Repository      string
	TargetRevision  string
}

func (k *GitRevisionKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/%s/%s/git-hash/%s/%s", k.OrgID, k.Fleet, k.TemplateVersion, k.Repository, k.TargetRevision)
}

type GitContentsKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	Repository      string
	TargetRevision  string
	Path            string
}

func (k *GitContentsKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/%s/%s/git-data/%s/%s/%s", k.OrgID, k.Fleet, k.TemplateVersion, k.Repository, k.TargetRevision, k.Path)
}

type K8sSecretKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	Namespace       string
	Name            string
}

func (k *K8sSecretKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/%s/%s/k8ssecret-data/%s/%s", k.OrgID, k.Fleet, k.TemplateVersion, k.Namespace, k.Name)
}

type HttpKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	URL             string
}

func (k *HttpKey) ComposeKey() string {
	md5sum := md5.Sum([]byte(k.URL)) //nolint: gosec
	return fmt.Sprintf("v1/%s/%s/%s/http-data/%x", k.OrgID, k.Fleet, k.TemplateVersion, md5sum)
}

// HttpFingerprintKey stores the ETag/Last-Modified fingerprint alongside the
// cached HTTP body so stale entries can be detected on DependencyChangeDetected
// without changing the HttpKey format.
type HttpFingerprintKey struct {
	OrgID           uuid.UUID
	Fleet           string
	TemplateVersion string
	URL             string
}

func (k *HttpFingerprintKey) ComposeKey() string {
	md5sum := md5.Sum([]byte(k.URL)) //nolint: gosec
	return fmt.Sprintf("v1/%s/%s/%s/http-fingerprint/%x", k.OrgID, k.Fleet, k.TemplateVersion, md5sum)
}

type DeviceKey struct {
	OrgID      uuid.UUID
	DeviceName string
}

func (d *DeviceKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/device/%s", d.OrgID, d.DeviceName)
}

type AwaitingReconnectionKey struct {
	OrgID      uuid.UUID
	DeviceName string
}

type EnrollmentCSRStatusKey struct {
	OrgID             uuid.UUID
	CertificateDigest string
}

func (e *EnrollmentCSRStatusKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/enrollment-csr-status/%s", e.OrgID, e.CertificateDigest)
}

func (a *AwaitingReconnectionKey) ComposeKey() string {
	return fmt.Sprintf("v1/%s/device/%s/awaiting-reconnect", a.OrgID, a.DeviceName)
}

// VmQuadletFilesKey is a content-addressed KV key for caching the Quadlet unit
// files produced by vm-to-quadlet. The key is global (not scoped to
// org/fleet/templateVersion) because the conversion is deterministic: the same
// vm.yaml input and render options always produce the same Quadlet files. The
// cached value is a JSON-encoded map[string]string (filename → content).
type VmQuadletFilesKey struct{}

func (k *VmQuadletFilesKey) ComposeKey(vmYAML []byte, launcherImage string, passtWorkarounds bool) string {
	h := sha256.New()
	_, _ = h.Write(vmYAML)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(launcherImage))
	_, _ = h.Write([]byte{0})
	if passtWorkarounds {
		_, _ = h.Write([]byte("passt=1"))
	} else {
		_, _ = h.Write([]byte("passt=0"))
	}
	return fmt.Sprintf("v1/vm-quadlet-files/%x", h.Sum(nil))
}

// AgentLinkDispatchKey records which replica holds a device's live agent
// link, so a request can be dispatched to the process that terminates that
// connection. The value names the replica and that connection's unique
// linkId; it is refreshed by the holding replica while the connection is open
// and removed when it closes. Refresh and deletion compare the stored value,
// so only the current holder may keep or remove its own registration.
type AgentLinkDispatchKey struct {
	OrgID      uuid.UUID
	DeviceName string
}

func (k *AgentLinkDispatchKey) ComposeKey() string {
	return fmt.Sprintf("v1/agentlink/dispatch/%s/%s", k.OrgID, k.DeviceName)
}

// AgentLinkRequestStreamKey is one replica's shared inbound stream of
// forwarded requests. It is shared by every device that replica holds a link
// for, so no single request's lifetime may expire it: it is bounded by
// capacity at publication instead, and a publication that would exceed the
// bound is rejected rather than trimming an entry another request is owed.
type AgentLinkRequestStreamKey struct {
	ReplicaID string
}

func (k *AgentLinkRequestStreamKey) ComposeKey() string {
	return fmt.Sprintf("v1/agentlink/requests/%s", k.ReplicaID)
}

// AgentLinkResponseKey holds the ordered response records of one forwarded
// logical request, including its terminal record.
//
// It is written by the replica holding the link the request runs on and read
// by the replica serving the caller. Its TTL is refreshed by the owner for as
// long as that link is still open -- deliberately not for as long as that link
// is still the device's current dispatch registration, because a superseded
// link keeps serving the requests already running on it.
//
// The key includes the requestId, which is service-wide unique and never
// reused, so response keys cannot collide across devices, replicas, requests
// or reconnects.
type AgentLinkResponseKey struct {
	OrgID      uuid.UUID
	DeviceName string
	RequestID  string
}

func (k *AgentLinkResponseKey) ComposeKey() string {
	return fmt.Sprintf("v1/agentlink/responses/%s/%s/%s", k.OrgID, k.DeviceName, k.RequestID)
}

// AgentLinkRequestStateKey holds one forwarded request's claim phase together
// with the proof that its caller is still connected.
//
// It is the fence that makes a start happen at most once. It deliberately does
// not live on the response key, which is released once its reader is done: a
// fence that disappears with the data it protects is no fence. The serving
// replica creates it, renews it while its caller is there, and removes it when
// the caller goes.
type AgentLinkRequestStateKey struct {
	RequestID string
}

func (k *AgentLinkRequestStateKey) ComposeKey() string {
	return fmt.Sprintf("v1/agentlink/liveness/%s", k.RequestID)
}
