package registryconfig

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
)

const (
	stagingName    = "staging.json"
	stagingPrefix  = "flightctl-registry-auth-"
	stagingVersion = 1
)

var errUntrustedStagingParent = errors.New("untrusted registry authentication staging directory")

type stagedOutput struct {
	output
	path string
}

type stagingJournal struct {
	Version int            `json:"version"`
	Staging []stagingEntry `json:"staging"`
}

type stagingEntry struct {
	Base string `json:"base"`
	Dir  string `json:"dir"`
}

func (m *manager) BeforeUpdate(ctx context.Context, current, desired *v1beta1.DeviceSpec) error {
	plan, err := m.plan(ctx, desired)
	if err != nil {
		return err
	}
	committed := plan
	reconcileAuth := true
	if current != desired {
		var registries []v1beta1.RegistryConfigResource
		registries, committed, err = planTrust(current)
		if err != nil {
			return err
		}
		// A complete committed auth plan is required to identify obsolete paths.
		reconcileAuth = m.planAuth(ctx, registries, &committed) == nil
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	installed, err := m.matchingInstalledAuth(plan.files)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.recoverStagingLocked(); err != nil {
		return err
	}
	next := make(map[string]*stagedOutput, len(plan.files))
	for _, path := range slices.Sorted(maps.Keys(plan.files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if installed[path] {
			continue
		}
		file := plan.files[path]
		if !file.kind.isAuth() {
			// Pulls receive policy as explicit client options and find
			// certificates installed at their native paths.
			continue
		}
		if next[path], err = m.stageDesired(file); err != nil {
			return err
		}
	}
	hasLiveOSAuth, err := m.prepareLive(ctx, plan, committed, reconcileAuth)
	if err != nil {
		return err
	}
	_, authoredOSAuth := plan.authored.File(consts.OSTreeAuthPath)
	if desired.Os != nil && hasLiveOSAuth && !authoredOSAuth && next[consts.OSTreeAuthPath] == nil {
		// Keep the committed auth file live until approval while giving preparation an empty auth set.
		empty := output{kind: kindOSAuth, path: consts.OSTreeAuthPath, data: []byte(`{"auths":{}}`)}
		if next[empty.path], err = m.stageDesired(empty); err != nil {
			return err
		}
	}
	transport, err := m.transportFor(plan)
	if err != nil {
		return err
	}
	m.preparedFor = desired
	m.staged = next
	m.transport = transport
	return nil
}

func (m *manager) transportFor(plan desiredOutputs) (client.RegistryTransport, error) {
	transport := client.RegistryTransport{Insecure: plan.insecure}
	var rw fileio.ReadWriter
	for path, file := range plan.files {
		if file.kind != kindCA {
			continue
		}
		if rw == nil {
			var err error
			rw, err = m.factory(v1beta1.CurrentProcessUsername)
			if err != nil {
				return client.RegistryTransport{}, err
			}
			transport.CertDirs = make(map[string]string)
		}
		dir := filepath.Dir(path)
		transport.CertDirs[filepath.Base(dir)] = rw.PathFor(dir)
	}
	return transport, nil
}

func (m *manager) stageDesired(file output) (*stagedOutput, error) {
	if staged := m.staged[file.path]; staged != nil && staged.account == file.account && bytes.Equal(staged.data, file.data) {
		return staged, nil
	}
	return m.stage(file)
}

func (m *manager) matchingInstalledAuth(files map[string]output) (map[string]bool, error) {
	if len(files) == 0 {
		return nil, nil
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return nil, err
	}
	dir, err := m.openRecordDir(rw, false)
	if err != nil || dir == nil {
		return nil, err
	}
	// The read-only journal lookup finishes before releasing the anchor.
	defer func() { _ = dir.Close() }()
	previous, err := m.readRecord(dir)
	if err != nil {
		return nil, err
	}
	installed := make(map[string]bool)
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file, entry := files[path], previous[path]
		if file.kind != kindAuth || entry.Kind != kindAuth || entry.Installed == "" {
			continue
		}
		// Reuse the confirmed publication; a pending replacement still needs staging.
		_, matches, err := inspectOutput(rw, file, recordOutput{Installed: entry.Installed})
		if err != nil {
			return nil, err
		}
		if matches {
			installed[path] = true
		}
	}
	return installed, nil
}

func (m *manager) StageAuthoredAuth(user v1beta1.Username, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	account, err := m.lookup(user)
	if err != nil {
		return "", fmt.Errorf("%w: resolve execution account %q", deviceerrors.ErrInvalidConfigResource, user)
	}
	if staged := m.authored[user]; staged != nil && staged.account == account && bytes.Equal(staged.data, data) {
		return staged.path, nil
	}
	staged, err := m.stage(output{account: account, data: data})
	if err != nil {
		return "", err
	}
	if m.authored == nil {
		m.authored = make(map[v1beta1.Username]*stagedOutput)
	}
	m.authored[user] = staged
	return staged.path, nil
}

func (m *manager) stage(file output) (*stagedOutput, error) {
	if err := m.recoverStagingLocked(); err != nil {
		return nil, err
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return nil, err
	}
	base := filepath.Clean(os.TempDir())
	parent, err := openStageParent(rw, base)
	if err != nil {
		return nil, err
	}
	// The parent anchor only locates the staging directory.
	defer func() { _ = parent.Close() }()
	entry := stagingEntry{Base: base, Dir: stagingPrefix + rand.Text()}
	entries, err := m.readStagingLocked(rw)
	if err != nil {
		return nil, err
	}
	if err := m.writeStagingLocked(rw, append(entries, entry)); err != nil {
		return nil, err
	}
	dir, err := parent.OpenDir(entry.Dir, fileio.DirOptions{Create: true, Exclusive: true, Perm: 0o711})
	if err != nil {
		return nil, err
	}
	// ReplaceFileDurable checks the file close and directory sync.
	defer func() { _ = dir.Close() }()
	if err := dir.Revalidate(); err != nil {
		return nil, err
	}
	var opts []fileio.ReplaceOption
	if owner := file.owner(); owner != nil {
		opts = append(opts, fileio.WithOwner(*owner))
	}
	if err := dir.ReplaceFileDurable(authName, file.data, authMode, opts...); err != nil {
		return nil, err
	}
	return &stagedOutput{output: file, path: rw.PathFor(filepath.Join(dir.Path(), authName))}, nil
}

func openStageParent(rw fileio.ReadWriter, base string) (fileio.Anchor, error) {
	if !filepath.IsAbs(base) || base == "/" {
		return nil, fmt.Errorf("temporary directory must be an absolute non-root path")
	}
	a, err := openDirectory(rw, base, false)
	if errors.Is(err, deviceerrors.ErrUnsafeFileType) {
		return nil, fmt.Errorf("%w %q: %w", errUntrustedStagingParent, base, err)
	}
	if err != nil {
		return nil, err
	}
	info, err := a.Lstat(".")
	if err != nil {
		_ = a.Close() // Preserve the staging directory stat error.
		return nil, err
	}
	if (info.UID != 0 && int(info.UID) != os.Geteuid()) || (info.Perm&0o022 != 0 && info.Perm&fs.ModeSticky == 0) {
		_ = a.Close() // Release the rejected staging directory.
		return nil, fmt.Errorf("%w %q", errUntrustedStagingParent, base)
	}
	if err := a.Revalidate(); err != nil {
		_ = a.Close() // Preserve the staging path validation error.
		return nil, err
	}
	return a, nil
}

func (m *manager) StagedPath(livePath string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if staged := m.staged[livePath]; staged != nil {
		return staged.path, true
	}
	return "", false
}

func (m *manager) StagedTransport() client.RegistryTransport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return client.RegistryTransport{
		Insecure: maps.Clone(m.transport.Insecure),
		CertDirs: maps.Clone(m.transport.CertDirs),
	}
}

func (m *manager) AfterUpdate(_ context.Context, desired *v1beta1.DeviceSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.preparedFor != desired {
		return nil
	}
	return m.cleanupLocked(true)
}

func (m *manager) Cleanup() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cleanupLocked(false)
}

func (m *manager) cleanupLocked(deferUntrustedParent bool) error {
	m.preparedFor = nil
	m.staged = nil
	m.transport = client.RegistryTransport{}
	m.authored = nil
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return err
	}
	return m.removeStagingLocked(rw, deferUntrustedParent)
}

// Recover the previous process's staging before creating any directories in
// this process, where in-flight pulls can keep using older staging paths.
func (m *manager) recoverStagingLocked() error {
	if m.stagingRecovered {
		return nil
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return err
	}
	if err := m.removeStagingLocked(rw, true); err != nil {
		return err
	}
	m.stagingRecovered = true
	return nil
}

func (m *manager) readStagingLocked(rw fileio.ReadWriter) ([]stagingEntry, error) {
	dir, err := m.openRecordDir(rw, false)
	if err != nil || dir == nil {
		return nil, err
	}
	// The journal can be closed after reading its contents.
	defer func() { _ = dir.Close() }()
	data, err := dir.ReadFile(stagingName, maxRecordSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var journal stagingJournal
	if err := json.Unmarshal(data, &journal); err != nil || journal.Version != stagingVersion {
		return nil, fmt.Errorf("invalid registry staging journal")
	}
	for _, entry := range journal.Staging {
		if !validStagingBase(entry.Base) || !validStagingDirName(entry.Dir) {
			return nil, fmt.Errorf("invalid registry staging journal destination")
		}
	}
	return journal.Staging, nil
}

func validStagingBase(base string) bool {
	return filepath.IsAbs(base) && filepath.Clean(base) == base && base != "/"
}

func validStagingDirName(name string) bool {
	return strings.HasPrefix(name, stagingPrefix) && filepath.Base(name) == name
}

func (m *manager) writeStagingLocked(rw fileio.ReadWriter, entries []stagingEntry) error {
	dir, err := m.openRecordDir(rw, len(entries) != 0)
	if err != nil || dir == nil {
		return err
	}
	// The replacement or unlink syncs the journal directory.
	defer func() { _ = dir.Close() }()
	if err := dir.Revalidate(); err != nil {
		return err
	}
	if len(entries) == 0 {
		return dir.RemoveFile(stagingName)
	}
	data, err := json.Marshal(stagingJournal{Version: stagingVersion, Staging: entries})
	if err != nil {
		return err
	}
	if len(data) > maxRecordSize {
		return fmt.Errorf("registry staging journal exceeds size limit")
	}
	return dir.ReplaceFileDurable(stagingName, data, authMode)
}

// Keep entries under untrusted parents for a later cleanup, allowing updates
// to proceed while staging itself still validates its destination.
func (m *manager) removeStagingLocked(rw fileio.ReadWriter, deferUntrustedParent bool) error {
	entries, err := m.readStagingLocked(rw)
	if err != nil {
		return err
	}
	var errs []error
	remaining := entries[:0]
	for _, entry := range entries {
		if err := removeStaging(rw, entry); err != nil {
			if !deferUntrustedParent || !errors.Is(err, errUntrustedStagingParent) {
				errs = append(errs, err)
			}
			remaining = append(remaining, entry)
		}
	}
	if len(remaining) != len(entries) {
		errs = append(errs, m.writeStagingLocked(rw, remaining))
	}
	return errors.Join(errs...)
}

func removeStaging(rw fileio.ReadWriter, entry stagingEntry) error {
	parent, err := openStageParent(rw, entry.Base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Preserve the removal result when releasing the parent anchor.
	defer func() { _ = parent.Close() }()
	info, err := parent.Lstat(entry.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return parent.Sync()
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || int(info.UID) != os.Geteuid() {
		// A replacement is left alone; sync the loss of the original directory before retiring the entry.
		return parent.Sync()
	}
	// Allow the auth file and a temporary file from an interrupted replacement.
	if _, err := parent.RemoveTree(context.Background(), entry.Dir, fileio.RemoveBounds{MaxDepth: 1, MaxNodes: 3, MaxWork: 24}); err != nil {
		return err
	}
	return parent.Sync()
}
