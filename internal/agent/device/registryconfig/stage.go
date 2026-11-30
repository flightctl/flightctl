package registryconfig

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
)

type stagedOutput struct {
	output
	path string
	dir  string
	base string
}

func (m *manager) BeforeUpdate(ctx context.Context, desired *v1beta1.DeviceSpec) error {
	plan, err := m.plan(ctx, desired)
	if err != nil {
		return err
	}
	installed, err := m.matchingInstalledAuth(plan.files)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	next := make(map[string]*stagedOutput, len(plan.files))
	for _, path := range slices.Sorted(maps.Keys(plan.files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if installed[path] {
			continue
		}
		file := plan.files[path]
		if file.kind == kindPolicy {
			// Pulls receive policy as explicit client options.
			continue
		}
		staged := m.staged[path]
		if staged == nil || staged.account != file.account || !bytes.Equal(staged.data, file.data) {
			staged, err = m.stage(file)
			if err != nil {
				return err
			}
		}
		next[path] = staged
	}
	m.preparedFor = desired
	m.staged = next
	m.insecure = plan.insecure
	if plan.policySuppressed {
		return m.withdrawPolicy(ctx, plan)
	}
	return nil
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
	staged, err := m.stage(output{path: filepath.Join(account.HomeDir, consts.ContainersAuthRelativePath), account: account, data: data})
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
	// Certificate directories are listed by client processes of any account;
	// auth directories only need to be traversable by the file's owner.
	name, perm := "flightctl-registry-auth-"+rand.Text(), fs.FileMode(0o711)
	if file.kind == kindCA {
		name, perm = "flightctl-registry-ca-"+rand.Text(), systemDirMode
	}
	dir, err := parent.OpenDir(name, fileio.DirOptions{Create: true, Exclusive: true, Perm: perm})
	if err != nil {
		return nil, err
	}
	// ReplaceFileDurable checks the file close and directory sync.
	defer func() { _ = dir.Close() }()
	staged := &stagedOutput{output: file, dir: name, base: base, path: rw.PathFor(filepath.Join(dir.Path(), file.name()))}
	m.all = append(m.all, staged)
	if err := dir.Revalidate(); err != nil {
		return nil, err
	}
	var opts []fileio.ReplaceOption
	if owner := file.owner(); owner != nil {
		opts = append(opts, fileio.WithOwner(*owner))
	}
	if err := dir.ReplaceFileDurable(file.name(), file.data, file.mode(), opts...); err != nil {
		return nil, err
	}
	return staged, nil
}

func openStageParent(rw fileio.ReadWriter, base string) (fileio.Anchor, error) {
	if !filepath.IsAbs(base) || base == "/" {
		return nil, fmt.Errorf("temporary directory must be an absolute non-root path")
	}
	a, err := openDirectory(rw, base, false)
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
		return nil, fmt.Errorf("untrusted registry authentication staging directory %q", base)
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
	var transport client.RegistryTransport
	for path, staged := range m.staged {
		if staged.kind != kindCA {
			continue
		}
		if transport.CertDirs == nil {
			transport.CertDirs = make(map[string]string)
		}
		transport.CertDirs[filepath.Base(filepath.Dir(path))] = filepath.Dir(staged.path)
	}
	if len(m.insecure) > 0 {
		transport.Insecure = maps.Clone(m.insecure)
	}
	return transport
}

func (m *manager) AfterUpdate(_ context.Context, desired *v1beta1.DeviceSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.preparedFor != desired {
		return nil
	}
	return m.cleanupLocked()
}

func (m *manager) Cleanup() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cleanupLocked()
}

func (m *manager) cleanupLocked() error {
	m.preparedFor = nil
	m.staged = nil
	m.insecure = nil
	m.authored = nil
	if len(m.all) == 0 {
		return nil
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return err
	}
	var errs []error
	remaining := m.all[:0]
	for _, staged := range m.all {
		if err := removeStaging(rw, staged); err != nil {
			errs = append(errs, err)
			remaining = append(remaining, staged)
		}
	}
	clear(m.all[len(remaining):])
	m.all = remaining
	return errors.Join(errs...)
}

func removeStaging(rw fileio.ReadWriter, staged *stagedOutput) error {
	parent, err := openStageParent(rw, staged.base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Preserve the removal result when releasing the parent anchor.
	defer func() { _ = parent.Close() }()
	_, err = parent.RemoveTree(context.Background(), staged.dir, fileio.RemoveBounds{MaxDepth: 1, MaxNodes: 2, MaxWork: 24})
	return err
}
