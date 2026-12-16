package nvidia

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
)

// trustedTestRW wraps a real fileio.ReadWriter backed by t.TempDir and
// overrides File.Info() to return controlled metadata (UID=0, mode 0640,
// nlink 1, regular type) so readProvisionedTrustFile accepts the files.
// No host ownership tricks or privilege; purely a test-only double for the
// opened-file metadata check in auth_qualification.go:91.
type trustedTestRW struct {
	fileio.ReadWriter
	root string
	t    *testing.T
}

func newTrustedTestRW(t *testing.T, root string) *trustedTestRW {
	t.Helper()
	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(root)),
		fileio.NewWriter(fileio.WithWriterRootDir(root)),
	)
	return &trustedTestRW{ReadWriter: rw, root: root, t: t}
}

func (rw *trustedTestRW) OpenAnchor(path string, opts fileio.DirOptions) (fileio.Anchor, error) {
	// Open real anchor on the tempdir filesystem.
	realAnchor, err := rw.ReadWriter.OpenAnchor(path, fileio.DirOptions{})
	if err != nil {
		return nil, err
	}
	return &trustedTestAnchor{Anchor: realAnchor, root: rw.root, t: rw.t}, nil
}

func (rw *trustedTestRW) ResolveTrustedPath(p string) (string, error) {
	return filepath.Join(rw.root, p), nil
}

type trustedTestAnchor struct {
	fileio.Anchor
	root string
	t    *testing.T
}

func (a *trustedTestAnchor) OpenFile(rel string) (fileio.File, error) {
	f, err := a.Anchor.OpenFile(rel)
	if err != nil {
		return nil, err
	}
	return &trustedTestFile{File: f}, nil
}

func (a *trustedTestAnchor) OpenDir(name string, opts fileio.DirOptions) (fileio.Anchor, error) {
	real, err := a.Anchor.OpenDir(name, fileio.DirOptions{})
	if err != nil {
		return nil, err
	}
	return &trustedTestAnchor{Anchor: real, root: a.root, t: a.t}, nil
}

func (a *trustedTestAnchor) ReadFile(rel string, limit int64) ([]byte, error) {
	return a.Anchor.ReadFile(rel, limit)
}

type trustedTestFile struct {
	fileio.File
}

func (f *trustedTestFile) Info() fileio.EntryInfo {
	real := f.File.Info()
	// Override metadata to pass readProvisionedTrustFile checks.
	real.UID = 0
	real.GID = 0
	real.Perm = 0o640
	real.Nlink = 1
	real.Type = 0 // regular file
	return real
}

func (f *trustedTestFile) Stat() (fileio.EntryInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return info, err
	}
	info.UID = 0
	info.GID = 0
	info.Perm = 0o640
	info.Nlink = 1
	info.Type = 0
	return info, nil
}

// badMetadataTestRW is like trustedTestRW but returns controlled BAD metadata
// for files matching a specific path pattern, to test rejection.
type badMetadataTestRW struct {
	*trustedTestRW
	badPath      string                                  // relative path fragment to match
	badInfo      func(fileio.EntryInfo) fileio.EntryInfo // mutator
	badInfoCalls int                                     // times Info() called on matched file
	badReadCalls int                                     // times ReadAt() called on matched file
}

func (rw *badMetadataTestRW) OpenAnchor(path string, opts fileio.DirOptions) (fileio.Anchor, error) {
	realAnchor, err := rw.trustedTestRW.OpenAnchor(path, opts)
	if err != nil {
		return nil, err
	}
	ta := realAnchor.(*trustedTestAnchor)
	return &badMetadataAnchor{trustedTestAnchor: ta, badPath: rw.badPath, badInfo: rw.badInfo, infoCalls: &rw.badInfoCalls, readCalls: &rw.badReadCalls}, nil
}

type badMetadataAnchor struct {
	*trustedTestAnchor
	badPath   string
	badInfo   func(fileio.EntryInfo) fileio.EntryInfo
	infoCalls *int
	readCalls *int
}

func (a *badMetadataAnchor) OpenFile(rel string) (fileio.File, error) {
	f, err := a.trustedTestAnchor.OpenFile(rel)
	if err != nil {
		return nil, err
	}
	if strings.Contains(rel, a.badPath) || rel == a.badPath {
		return &badMetadataFile{trustedTestFile: f.(*trustedTestFile), mutator: a.badInfo, infoCalls: a.infoCalls, readCalls: a.readCalls}, nil
	}
	return f, nil
}

func (a *badMetadataAnchor) OpenDir(name string, opts fileio.DirOptions) (fileio.Anchor, error) {
	real, err := a.trustedTestAnchor.OpenDir(name, opts)
	if err != nil {
		return nil, err
	}
	ta := real.(*trustedTestAnchor)
	return &badMetadataAnchor{trustedTestAnchor: ta, badPath: a.badPath, badInfo: a.badInfo, infoCalls: a.infoCalls, readCalls: a.readCalls}, nil
}

type badMetadataFile struct {
	*trustedTestFile
	mutator   func(fileio.EntryInfo) fileio.EntryInfo
	infoCalls *int
	readCalls *int
}

func (f *badMetadataFile) Info() fileio.EntryInfo {
	*f.infoCalls++
	info := f.trustedTestFile.Info()
	return f.mutator(info)
}

func (f *badMetadataFile) ReadAt(p []byte, off int64) (int, error) {
	*f.readCalls++
	return f.trustedTestFile.ReadAt(p, off)
}

// syntheticVerifierExec wraps a real CommonExecuter, counting actual CMS
// subprocess calls via CommandContext. Delegates to real OpenSSL for valid
// verification but can deterministically fail on the N-th call.
type syntheticVerifierExec struct {
	calls  int
	failAt int // 0 = never fail; >0 = fail on the N-th CommandContext call
	inner  executer.Executer
}

func newSyntheticVerifier(failAt int) *syntheticVerifierExec {
	return &syntheticVerifierExec{failAt: failAt, inner: executer.NewCommonExecuter()}
}

func (e *syntheticVerifierExec) CommandContext(ctx context.Context, cmd string, args ...string) *exec.Cmd {
	e.calls++
	if e.failAt > 0 && e.calls >= e.failAt {
		return exec.CommandContext(ctx, "false")
	}
	return e.inner.CommandContext(ctx, cmd, args...)
}
func (e *syntheticVerifierExec) Execute(cmd string, args ...string) (string, string, int) {
	return e.inner.Execute(cmd, args...)
}
func (e *syntheticVerifierExec) ExecuteWithContext(ctx context.Context, cmd string, args ...string) (string, string, int) {
	return e.inner.ExecuteWithContext(ctx, cmd, args...)
}
func (e *syntheticVerifierExec) ExecuteWithContextFromDir(ctx context.Context, wd string, cmd string, args []string, env ...string) (string, string, int) {
	return e.inner.ExecuteWithContextFromDir(ctx, wd, cmd, args, env...)
}
func (e *syntheticVerifierExec) ExecuteWithBoundedOutputFromDir(ctx context.Context, wd string, cmd string, args []string, maxOut int, env ...string) (string, string, int) {
	return e.inner.ExecuteWithBoundedOutputFromDir(ctx, wd, cmd, args, maxOut, env...)
}

// Suppress unused imports.
var (
	_ = bytes.NewReader
	_ = io.EOF
	_ = fs.ModeDir
	_ = os.ReadFile
	_ = context.Background
)
