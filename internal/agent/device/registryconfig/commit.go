package registryconfig

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/userutil"
)

const (
	recordDir        = "registry-config"
	recordName       = "outputs.json"
	recordVersion    = 1
	maxRecordSize    = 4 << 20
	maxPolicySize    = 1 << 20
	publicationAttr  = "user.flightctl.registry-auth"
	publicationLimit = 64
)

type serviceReloader interface {
	RequestReload(ctx context.Context, unit string) error
}

type record struct {
	Version int            `json:"version"`
	Outputs []recordOutput `json:"outputs"`
}

type recordOutput struct {
	Kind      outputKind `json:"kind,omitempty"`
	Path      string     `json:"path"`
	UID       uint32     `json:"uid"`
	GID       uint32     `json:"gid"`
	Installed string     `json:"installed,omitempty"`
	Pending   string     `json:"pending,omitempty"`
	// CreatedDir records that publishing created the parent directory, which
	// is removed with the file when it is left empty.
	CreatedDir bool `json:"createdDir,omitempty"`
}

// target returns the output location an entry describes, without contents.
func (f recordOutput) target() (output, bool) {
	file := output{kind: f.Kind, path: f.Path}
	switch f.Kind {
	case kindAuth:
		home, ok := strings.CutSuffix(f.Path, "/"+consts.ContainersAuthRelativePath)
		file.account = userutil.Account{HomeDir: home, UID: f.UID, GID: f.GID}
		return file, ok
	case kindHelmAuth:
		file.account.HomeDir = rootHome
		return file, true
	case kindOSAuth, kindCA, kindPolicy, kindContainerdHosts, kindContainerdCA:
		return file, true
	default:
		return file, false
	}
}

func (m *manager) Sync(ctx context.Context, desired *v1beta1.DeviceSpec) ([]string, error) {
	var runtimeSpec *v1beta1.DeviceSpec
	// Rollback skips preparation and uses the live endpoint.
	if m.preparedFor == desired {
		runtimeSpec = desired
	}
	plan, err := m.plan(ctx, desired, runtimeSpec)
	if err != nil {
		return nil, err
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return nil, err
	}
	dir, err := m.openRecordDir(rw, len(plan.files) > 0)
	if err != nil || dir == nil {
		return nil, err
	}
	// Journal updates report sync errors before releasing the anchor.
	defer func() { _ = dir.Close() }()
	previous, err := m.readRecord(dir)
	if err != nil {
		return nil, err
	}
	if err := m.apply(ctx, rw, dir, previous, plan); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(plan.files)), nil
}

// prepareLive publishes native pull prerequisites and reconciles recorded
// outputs against committed intent. Approval gates live auth and policy
// expansions unrelated to runtime prefetch.
func (m *manager) prepareLive(ctx context.Context, plan, committed desiredOutputs, reconcileAuth bool) error {
	files := make(map[string]output)
	for path, file := range plan.files {
		if file.kind.isNativeTrust() {
			files[path] = file
		}
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return err
	}
	dir, err := m.openRecordDir(rw, len(files) > 0 || len(plan.helmInsecure) > 0)
	if err != nil || dir == nil {
		return err
	}
	defer dir.Close()
	previous, err := m.readRecord(dir)
	if err != nil {
		return err
	}
	obsolete, err := planRecordedRecovery(rw, previous, plan, committed, files, reconcileAuth)
	if err != nil {
		return err
	}
	path := consts.ContainersPolicyAggregatePath
	policy, withdraw, err := provisionalPolicy(rw, previous[path], plan)
	if err != nil {
		return err
	}
	if policy != nil {
		files[path] = *policy
	}
	journal, published, err := publish(ctx, rw, dir, previous, files)
	if err != nil {
		return err
	}
	policyChanged := previous[path].Installed != published[path].Installed
	if withdraw {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := published[path]
		remove := true
		if _, authored := plan.authored.File(path); authored {
			if remove, err = publishedForHandover(rw, entry); err != nil {
				return err
			}
		}
		if remove {
			if policyChanged, err = withdrawPolicy(rw, dir, journal, entry); err != nil {
				return err
			}
		} else if policyChanged, err = policyMissingAfterPublication(rw, entry); err != nil {
			return err
		}
		delete(published, path)
	}
	for _, path := range obsolete {
		if err := ctx.Err(); err != nil {
			return err
		}
		removed, err := removeOutput(rw, published[path], true)
		if err != nil {
			return err
		}
		if removed {
			delete(published, path)
		}
	}
	if policyChanged {
		m.requestPolicyReload(ctx, plan)
	}
	if !maps.Equal(journal, published) {
		return writeRecord(dir, published)
	}
	return nil
}

// planRecordedRecovery restores committed prerequisites and identifies
// recorded overrides to withdraw before prefetch.
func planRecordedRecovery(rw fileio.ReadWriter, previous map[string]recordOutput, plan, committed desiredOutputs, files map[string]output, reconcileAuth bool) ([]string, error) {
	var obsolete []string
	aliased := desiredAlias(rw, plan.files)
	for _, path := range slices.Sorted(maps.Keys(previous)) {
		entry := previous[path]
		if !entry.Kind.isNativeTrust() && !(entry.Kind.isAuth() && reconcileAuth) {
			continue
		}
		if _, desired := plan.files[path]; desired {
			continue
		}
		_, authored := plan.authored.File(path)
		// Retained Helm registries returning to default trust must stop using their generated overrides.
		useDefault := entry.Kind.isContainerd() && plan.containerdDefaults[filepath.Base(filepath.Dir(path))]
		if file, ok := committed.files[path]; ok && (!useDefault || authored) {
			if authored {
				// Keep an authored replacement already installed by ordinary config.
				installed, err := publishedForHandover(rw, entry)
				if err != nil {
					return nil, err
				}
				if !installed {
					continue
				}
			}
			files[path] = file
		} else if _, committedAuthored := committed.authored.File(path); !authored && !committedAuthored && !aliased(path) {
			obsolete = append(obsolete, path)
		}
	}
	return obsolete, nil
}

// desiredAlias reports whether a recorded path reaches the same file as a
// desired output through trusted links. Retiring such a record leaves the
// file to the desired output. Paths that cannot be resolved never match.
func desiredAlias(rw fileio.ReadWriter, files map[string]output) func(string) bool {
	var desired map[string]bool
	return func(path string) bool {
		if desired == nil {
			desired = make(map[string]bool, len(files))
			for file := range files {
				if resolved, err := rw.ResolveTrustedPath(file); err == nil {
					desired[resolved] = true
				}
			}
		}
		resolved, err := rw.ResolveTrustedPath(path)
		return err == nil && desired[resolved]
	}
}

// provisionalPolicy retains eligible live entries and adds the policy needed
// by CRI-O prefetch. Authored policy takes precedence over the whole aggregate.
func provisionalPolicy(rw fileio.ReadWriter, entry recordOutput, plan desiredOutputs) (*output, bool, error) {
	if plan.policySuppressed {
		return nil, entry.Path != "", nil
	}
	var live map[string]bool
	if entry.Path != "" {
		var err error
		live, err = livePolicy(rw, entry)
		if err != nil {
			return nil, false, err
		}
	}
	kept := make(map[string]bool)
	for registry := range live {
		if plan.insecure[registry] {
			kept[registry] = true
		}
	}
	maps.Copy(kept, plan.helmInsecure)
	switch {
	case len(kept) == 0:
		return nil, entry.Path != "", nil
	case len(plan.helmInsecure) == 0 && maps.Equal(kept, live) && entry.Pending == "":
		return nil, false, nil
	default:
		return &output{kind: kindPolicy, path: consts.ContainersPolicyAggregatePath, data: encodePolicyAggregate(kept)}, false, nil
	}
}

// livePolicy returns endpoints from a recognized published aggregate.
func livePolicy(rw fileio.ReadWriter, entry recordOutput) (map[string]bool, error) {
	file, _ := entry.target() // readRecord has validated the path.
	dir, err := openOutputDir(rw, file, destinationOptions{readOnly: true})
	if err != nil || dir == nil {
		return nil, err
	}
	defer dir.Close()
	data, err := dir.ReadFile(file.name(), maxPolicySize)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, deviceerrors.ErrFileLimitExceeded):
		return nil, nil
	case err != nil:
		return nil, err
	}
	id, err := publishedID(dir, file.name(), entry)
	if err != nil || id == "" {
		return nil, err
	}
	return decodePolicyAggregate(data), nil
}

// stillPublished reports whether the file at entry's path carries one of its
// publication markers.
func stillPublished(rw fileio.ReadWriter, entry recordOutput) (bool, error) {
	file, _ := entry.target() // readRecord has validated the path.
	dir, err := openOutputDir(rw, file, destinationOptions{readOnly: true})
	if err != nil || dir == nil {
		return false, err
	}
	defer dir.Close()
	id, err := publishedID(dir, file.name(), entry)
	return id != "", err
}

// An unsafe leaf belongs to ordinary config during an authored handover.
func publishedForHandover(rw fileio.ReadWriter, entry recordOutput) (bool, error) {
	installed, err := stillPublished(rw, entry)
	if errors.Is(err, errUnsafeDestinationLeaf) {
		return false, nil
	}
	return installed, err
}

func (m *manager) IsManagedAuth(livePath string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return false, err
	}
	dir, err := m.openRecordDir(rw, false)
	if err != nil || dir == nil {
		return false, err
	}
	defer dir.Close()
	outputs, err := m.readRecord(dir)
	if err != nil {
		return false, err
	}
	entry, ok := outputs[livePath]
	if !ok || !entry.Kind.isAuth() {
		return false, nil
	}
	return stillPublished(rw, entry)
}

func (m *manager) openRecordDir(rw fileio.ReadWriter, create bool) (fileio.Anchor, error) {
	if !filepath.IsAbs(m.dataDir) || m.dataDir == "/" {
		return nil, fmt.Errorf("invalid data directory for registry configuration")
	}
	a, err := rw.OpenAnchor(m.dataDir, fileio.DirOptions{Trusted: true})
	if !create && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The parent anchor only locates the independently opened journal directory.
	defer func() { _ = a.Close() }()
	if err := a.Revalidate(); err != nil {
		return nil, err
	}
	dir, err := a.OpenDir(recordDir, fileio.DirOptions{Trusted: true, Create: create})
	if !create && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return dir, err
}

func (m *manager) apply(ctx context.Context, rw fileio.ReadWriter, dir fileio.Anchor, previous map[string]recordOutput, plan desiredOutputs) error {
	journal, published, err := publish(ctx, rw, dir, previous, plan.files)
	if err != nil {
		return err
	}
	policy := consts.ContainersPolicyAggregatePath
	policyChanged := previous[policy].Installed != published[policy].Installed
	current := make(map[string]recordOutput, len(plan.files))
	for path := range plan.files {
		current[path] = published[path]
	}
	aliased := desiredAlias(rw, plan.files)
	for _, path := range slices.Sorted(maps.Keys(previous)) {
		if _, keep := current[path]; keep {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := previous[path]
		if _, authored := plan.authored.File(path); authored {
			// Keep accounting for the generated file until ordinary config replaces it.
			installed, err := publishedForHandover(rw, entry)
			if err != nil {
				return err
			}
			if installed {
				current[path] = entry
			} else if path == policy {
				if policyChanged, err = policyMissingAfterPublication(rw, entry); err != nil {
					return err
				}
			}
			continue
		}
		if path == policy {
			if policyChanged, err = withdrawPolicy(rw, dir, journal, entry); err != nil {
				return err
			}
		} else if !aliased(path) {
			if _, err := removeOutput(rw, entry, false); err != nil {
				return err
			}
		}
	}
	if policyChanged {
		m.requestPolicyReload(ctx, plan)
	}
	if !maps.Equal(journal, current) {
		return writeRecord(dir, current)
	}
	return nil
}

// withdrawPolicy includes interrupted removals of confirmed publications.
// A pending initial write only requires activation if it reached the live path.
func withdrawPolicy(rw fileio.ReadWriter, dir fileio.Anchor, journal map[string]recordOutput, entry recordOutput) (bool, error) {
	changed := entry.Installed != ""
	if !changed {
		var err error
		changed, err = stillPublished(rw, entry)
		if err != nil {
			return false, err
		}
		if changed {
			// Confirm publication durably while the file still proves it was installed.
			confirmed := entry
			confirmed.Installed, confirmed.Pending = entry.Pending, ""
			journal[entry.Path] = confirmed
			if err := writeRecord(dir, journal); err != nil {
				return false, err
			}
		}
	}
	_, err := removeOutput(rw, entry, false)
	return changed, err
}

// A missing policy during an authored handover may be an interrupted withdrawal.
func policyMissingAfterPublication(rw fileio.ReadWriter, entry recordOutput) (bool, error) {
	if entry.Installed == "" {
		return false, nil
	}
	file, _ := entry.target() // readRecord has validated the path.
	dir, err := openOutputDir(rw, file, destinationOptions{readOnly: true})
	if errors.Is(err, errUnsafeDestinationLeaf) {
		return false, nil
	}
	if err != nil || dir == nil {
		return dir == nil, err
	}
	defer dir.Close()
	_, err = dir.Lstat(file.name())
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, err
}

func (m *manager) requestPolicyReload(ctx context.Context, plan desiredOutputs) {
	if m.systemd == nil {
		return
	}
	runtime := plan.runtime
	if runtime == "" {
		var err error
		runtime, err = m.detectRuntime(ctx, plan.runtimeSpec)
		if err != nil {
			m.log.Debugf("Could not identify the runtime for registry policy activation: %v", err)
			return
		}
	}
	if runtime == client.CRIRuntimeCRIO {
		if err := m.systemd.RequestReload(ctx, "crio.service"); err != nil {
			m.log.Warnf("Could not request CRI-O registry policy reload: %v", err)
		}
	}
}

// publish writes files that differ from their live contents. It returns the
// record as durably journaled before any write, and the record that describes
// the files as installed. Entries for other paths are carried unchanged.
func publish(ctx context.Context, rw fileio.ReadWriter, dir fileio.Anchor, previous map[string]recordOutput, files map[string]output) (map[string]recordOutput, map[string]recordOutput, error) {
	journal, published := maps.Clone(previous), maps.Clone(previous)
	paths := slices.Sorted(maps.Keys(files))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		file := files[path]
		prior := previous[path]
		installed, matches, err := inspectOutput(rw, file, prior)
		if err != nil {
			return nil, nil, err
		}
		if installed == "" {
			// Keep confirmed path ownership while repairing a missing or replaced file.
			installed = prior.Installed
		}
		entry := recordOutput{Kind: file.kind, Path: path, UID: file.account.UID, GID: file.account.GID, Installed: installed, CreatedDir: prior.CreatedDir}
		if prior.Path == "" {
			if entry.CreatedDir, err = createsDirectory(rw, file); err != nil {
				return nil, nil, err
			}
		}
		if file.kind.isContainerd() {
			// Either sibling may outlive the other and need to remove the directory.
			entry.CreatedDir = entry.CreatedDir || previous[containerdSibling(file)].CreatedDir
		}
		if !matches {
			entry.Pending = rand.Text()
		}
		journal[path] = entry
		if entry.Pending != "" {
			entry.Installed, entry.Pending = entry.Pending, ""
		}
		published[path] = entry
	}
	// Keep both publication markers until the replacement and its directory entry are durable.
	if !maps.Equal(previous, journal) {
		if err := writeRecord(dir, journal); err != nil {
			return nil, nil, err
		}
	}
	for _, path := range paths {
		if pending := journal[path].Pending; pending != "" {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if err := writeOutput(rw, files[path], pending); err != nil {
				return nil, nil, err
			}
		}
	}
	return journal, published, nil
}

func (m *manager) readRecord(dir fileio.Anchor) (map[string]recordOutput, error) {
	outputs := make(map[string]recordOutput)
	data, err := dir.ReadFile(recordName, maxRecordSize)
	if errors.Is(err, fs.ErrNotExist) {
		return outputs, nil
	}
	if err != nil {
		return nil, err
	}
	var saved record
	if err := json.Unmarshal(data, &saved); err != nil || saved.Version != recordVersion {
		return nil, fmt.Errorf("invalid registry configuration output record")
	}
	for _, file := range saved.Outputs {
		if !m.validRecordTarget(file) {
			return nil, fmt.Errorf("invalid destination in registry configuration output record")
		}
		if (file.Installed == "" && file.Pending == "") || len(file.Installed) > publicationLimit || len(file.Pending) > publicationLimit {
			return nil, fmt.Errorf("invalid publication markers in registry configuration output record")
		}
		outputs[file.Path] = file
	}
	return outputs, nil
}

func (m *manager) validRecordTarget(entry recordOutput) bool {
	file, ok := entry.target()
	if !ok {
		return false
	}
	switch file.kind {
	case kindAuth:
		return m.allowedHome(file.account.HomeDir) && file.path == filepath.Join(file.account.HomeDir, consts.ContainersAuthRelativePath)
	case kindOSAuth:
		return file.path == consts.OSTreeAuthPath && !entry.CreatedDir
	case kindHelmAuth:
		return file.path == consts.HelmRegistryConfigPath && !entry.CreatedDir
	case kindCA:
		host := filepath.Dir(file.path)
		return validEndpointDir(filepath.Base(host)) && file.path == certificatePath(filepath.Base(host)) && filepath.Dir(host) == consts.ContainersCertsDir
	case kindPolicy:
		return file.path == consts.ContainersPolicyAggregatePath
	case kindContainerdHosts, kindContainerdCA:
		return validContainerdTarget(file)
	default:
		return false
	}
}

func writeRecord(dir fileio.Anchor, groups map[string]recordOutput) error {
	saved := record{Version: recordVersion, Outputs: make([]recordOutput, 0, len(groups))}
	for _, path := range slices.Sorted(maps.Keys(groups)) {
		saved.Outputs = append(saved.Outputs, groups[path])
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if len(data) > maxRecordSize {
		return fmt.Errorf("registry configuration output record exceeds size limit")
	}
	if err := dir.Revalidate(); err != nil {
		return err
	}
	return dir.ReplaceFileDurable(recordName, data, authMode)
}

func inspectOutput(rw fileio.ReadWriter, file output, previous recordOutput) (string, bool, error) {
	if previous.Installed == "" && previous.Pending == "" {
		return "", false, nil
	}
	dir, err := openOutputDir(rw, file, destinationOptions{readOnly: true, checkParentOwner: true})
	if err != nil || dir == nil {
		return "", false, err
	}
	// Inspection reports read errors and explicitly syncs pending publications.
	defer func() { _ = dir.Close() }()
	id, err := publishedID(dir, file.name(), previous)
	if err != nil || id == "" {
		return "", false, err
	}
	if id == previous.Pending {
		// A replacement can be visible even if its directory sync failed.
		if err := dir.Sync(); err != nil {
			return "", false, err
		}
	}
	matches, err := matchesOutput(dir, file)
	return id, matches, err
}

func publishedID(dir fileio.Anchor, name string, entry recordOutput) (string, error) {
	value, state, err := dir.GetXattr(name, publicationAttr, publicationLimit)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil || state != fileio.XattrPresent {
		return "", err
	}
	id := string(value)
	if id != "" && (id == entry.Installed || id == entry.Pending) {
		return id, nil
	}
	return "", nil
}

func writeOutput(rw fileio.ReadWriter, file output, id string) error {
	dir, err := openOutputDir(rw, file, destinationOptions{create: true, checkParentOwner: true})
	if err != nil {
		return err
	}
	// ReplaceFileDurable checks the file close and directory sync.
	defer func() { _ = dir.Close() }()
	if err := dir.Revalidate(); err != nil {
		return err
	}
	opts := []fileio.ReplaceOption{fileio.WithXattr(publicationAttr, []byte(id))}
	if owner := file.owner(); owner != nil {
		opts = append(opts, fileio.WithOwner(*owner))
	}
	return dir.ReplaceFileDurable(file.name(), file.data, file.mode(), opts...)
}

func matchesOutput(dir fileio.Anchor, desired output) (bool, error) {
	f, err := dir.OpenFile(desired.name())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Closing the read-only file just releases its descriptor.
	defer func() { _ = f.Close() }()
	info := f.Info()
	if info.Nlink != 1 {
		return false, fmt.Errorf("%w: %w", deviceerrors.ErrHardLinkedFile, deviceerrors.WithElement(desired.path))
	}
	if owner := desired.owner(); owner != nil && (info.UID != owner.UID || info.GID != owner.GID) {
		return false, nil
	}
	if info.Perm != desired.mode() || info.Size != int64(len(desired.data)) {
		return false, nil
	}
	data, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(desired.data))+1))
	return bytes.Equal(data, desired.data), err
}

// createsDirectory reports whether publishing native trust creates its host directory.
func createsDirectory(rw fileio.ReadWriter, file output) (bool, error) {
	if !file.kind.isNativeTrust() {
		return false, nil
	}
	dir, err := openOutputDir(rw, file, destinationOptions{readOnly: true})
	if err != nil {
		return false, err
	}
	if dir == nil {
		return true, nil
	}
	_ = dir.Close() // The existence check has finished.
	return false, nil
}

// removeOutput reports whether withdrawal is complete. Preparation keeps
// unmarked replacements and their records for reconciliation after approval.
func removeOutput(rw fileio.ReadWriter, entry recordOutput, publishedOnly bool) (bool, error) {
	removed, err := removeOutputFile(rw, entry, publishedOnly)
	if err != nil || !removed {
		return false, err
	}
	if entry.CreatedDir {
		_, err = rw.RemoveEmptyDir(filepath.Dir(entry.Path))
	}
	return err == nil, err
}

func removeOutputFile(rw fileio.ReadWriter, entry recordOutput, publishedOnly bool) (bool, error) {
	file, _ := entry.target() // readRecord has validated the path.
	dir, err := openOutputDir(rw, file, destinationOptions{})
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil || dir == nil {
		return err == nil, err
	}
	// Withdrawal checks directory sync before releasing the anchor.
	defer func() { _ = dir.Close() }()
	if err := dir.Revalidate(); err != nil {
		return false, err
	}
	if publishedOnly || entry.Installed == "" {
		id, err := publishedID(dir, file.name(), entry)
		if err != nil {
			return false, err
		}
		if id == "" {
			if publishedOnly {
				if _, err := dir.Lstat(file.name()); !errors.Is(err, fs.ErrNotExist) {
					return false, err
				}
			}
			// Complete any interrupted unlink before retiring accounting.
			err := dir.Sync()
			return err == nil, err
		}
	}
	err = dir.RemoveFile(file.name())
	return err == nil, err
}
