package firmware

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
)

// verifierMaxMemberBytes is the maximum byte extent allowed for a single
// verifier runtime member (executable, library, provider). This bounds the
// read and hash of each member to prevent unbounded allocation.
const verifierMaxMemberBytes int64 = 256 << 20 // 256 MiB

// verifierRuntimeMembers maps supported verification modes to their fixed
// qualified runtime members. Each member is a path relative to the host
// root directory. Only enumerated members are read and hashed.
var verifierRuntimeMembers = map[string][]string{
	VerifierModeEDK2FmpPKCS7V1: {
		"usr/bin/openssl",
	},
}

// verifierOpts controls verifier identity observation behavior.
// Production uses default values; tests may override checkOwnership.
type verifierOpts struct {
	checkOwnership bool // true in production; false allows non-root test files
}

var defaultVerifierOpts = verifierOpts{checkOwnership: true}

// ObserveVerifierIdentity reads the qualified runtime members for the
// given verification mode from the trusted root, checks ownership and
// integrity on each opened handle, and computes a deterministic
// content-bound identity from the exact bytes of the verified members
// and the mode string.
//
// The identity is computed from the mode and sorted member path→hash
// pairs, so changing any member or the mode changes the identity.
// Returns typed TrustPrerequisiteMissing if any member is missing,
// untrusted or cannot be read.
func ObserveVerifierIdentity(rw fileio.ReadWriter, mode string) (string, error) {
	return observeVerifierIdentityWith(rw, mode, defaultVerifierOpts)
}

func observeVerifierIdentityWith(rw fileio.ReadWriter, mode string, opts verifierOpts) (string, error) {
	members, ok := verifierRuntimeMembers[mode]
	if !ok {
		return "", trustError(fmt.Sprintf("unsupported verifier mode %q", mode))
	}
	if len(members) == 0 {
		return "", trustError("verifier mode has no qualified members")
	}

	// Open trusted root.
	root, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	if err != nil {
		return "", trustError("cannot open trusted root for verifier observation")
	}
	defer root.Close()

	// Hash each member using the same trusted same-open checks as
	// acquisition_readiness: UID=0, regular, no group/other write, nlink=1.
	type memberHash struct {
		path string
		hash string
	}
	hashes := make([]memberHash, 0, len(members))

	for _, rel := range members {
		f, err := root.OpenFile(rel)
		if err != nil {
			return "", trustError(fmt.Sprintf("verifier member %q not available", rel))
		}
		h, err := hashTrustedMember(f, rel, opts)
		f.Close()
		if err != nil {
			return "", err
		}
		hashes = append(hashes, memberHash{path: rel, hash: h})
	}

	// Sort by path for deterministic identity.
	sort.Slice(hashes, func(i, j int) bool {
		return hashes[i].path < hashes[j].path
	})

	// Compute identity: sha256(mode + sorted member path:hash pairs).
	identity := sha256.New()
	identity.Write([]byte("verifier-identity:"))
	identity.Write([]byte(mode))
	identity.Write([]byte{0})
	for _, mh := range hashes {
		identity.Write([]byte(mh.path))
		identity.Write([]byte{':'})
		identity.Write([]byte(mh.hash))
		identity.Write([]byte{0})
	}

	return hex.EncodeToString(identity.Sum(nil)), nil
}

// ObserveVerifierMembers reads the qualified runtime members for the
// given verification mode from the trusted root and returns their
// metadata (path, size, digest) for use in auth staging. The same
// trusted same-open ownership/type/mode checks as ObserveVerifierIdentity
// are applied. Each returned member's digest is independently computed
// from the bytes read through the same open handle.
func ObserveVerifierMembers(rw fileio.ReadWriter, mode string) ([]AuthStagedMember, error) {
	return observeVerifierMembersWith(rw, mode, defaultVerifierOpts)
}

func observeVerifierMembersWith(rw fileio.ReadWriter, mode string, opts verifierOpts) ([]AuthStagedMember, error) {
	members, ok := verifierRuntimeMembers[mode]
	if !ok {
		return nil, trustError(fmt.Sprintf("unsupported verifier mode %q", mode))
	}
	if len(members) == 0 {
		return nil, trustError("verifier mode has no qualified members")
	}
	root, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	if err != nil {
		return nil, trustError("cannot open trusted root for verifier member observation")
	}
	defer root.Close()

	result := make([]AuthStagedMember, 0, len(members))
	for _, rel := range members {
		f, err := root.OpenFile(rel)
		if err != nil {
			return nil, trustError(fmt.Sprintf("verifier member %q not available", rel))
		}
		h, err := hashTrustedMember(f, rel, opts)
		size := f.Size()
		f.Close()
		if err != nil {
			return nil, err
		}
		result = append(result, AuthStagedMember{
			RelPath: rel,
			Size:    size,
			Digest:  h,
		})
	}
	return result, nil
}

// ComputeVerifierIdentityFromMembers computes the canonical verifier
// identity from pre-observed member data (path and digest), without
// reopening any files. This eliminates the TOCTOU window between
// ObserveVerifierIdentity and ObserveVerifierMembers by computing
// the identity from the same single observation.
func ComputeVerifierIdentityFromMembers(mode string, members []AuthStagedMember) string {
	if len(members) == 0 || mode == "" {
		return ""
	}
	type mh struct {
		path string
		hash string
	}
	hashes := make([]mh, len(members))
	for i, m := range members {
		hashes[i] = mh{path: m.RelPath, hash: m.Digest}
	}
	sort.Slice(hashes, func(i, j int) bool {
		return hashes[i].path < hashes[j].path
	})
	identity := sha256.New()
	identity.Write([]byte("verifier-identity:"))
	identity.Write([]byte(mode))
	identity.Write([]byte{0})
	for _, h := range hashes {
		identity.Write([]byte(h.path))
		identity.Write([]byte{':'})
		identity.Write([]byte(h.hash))
		identity.Write([]byte{0})
	}
	return hex.EncodeToString(identity.Sum(nil))
}

// ReadVerifierForExec opens the qualified verifier runtime member through
// the trusted root with same metadata checks as ObserveVerifierMembers,
// hashes it, reads all bytes in one trusted open, and computes the identity.
// Returns identity, the raw bytes, the member metadata, and an error.
// This eliminates any TOCTOU between observation and byte capture.
func ReadVerifierForExec(rw fileio.ReadWriter, mode string) (identity string, memberBytes []byte, member AuthStagedMember, retErr error) {
	return readVerifierForExecWith(rw, mode, defaultVerifierOpts)
}

func readVerifierForExecWith(rw fileio.ReadWriter, mode string, opts verifierOpts) (string, []byte, AuthStagedMember, error) {
	members, ok := verifierRuntimeMembers[mode]
	if !ok || len(members) != 1 {
		// The exec handoff seals and executes exactly one member. A mode with
		// several members would silently execute only the first, so it fails
		// closed until the handoff carries an explicit exec target.
		return "", nil, AuthStagedMember{}, trustError("verifier mode does not have exactly one executable member")
	}
	root, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	if err != nil {
		return "", nil, AuthStagedMember{}, trustError("cannot open trusted root")
	}
	defer root.Close()

	type readResult struct {
		path  string
		hash  string
		bytes []byte
		size  int64
	}
	results := make([]readResult, 0, len(members))

	for _, rel := range members {
		f, err := root.OpenFile(rel)
		if err != nil {
			return "", nil, AuthStagedMember{}, trustError(fmt.Sprintf("verifier member %q not available", rel))
		}
		hash, data, err := hashAndReadTrustedMember(f, rel, opts)
		f.Close()
		if err != nil {
			return "", nil, AuthStagedMember{}, err
		}
		results = append(results, readResult{path: rel, hash: hash, bytes: data, size: int64(len(data))})
	}

	staged := make([]AuthStagedMember, len(results))
	for i, r := range results {
		staged[i] = AuthStagedMember{RelPath: r.path, Size: r.size, Digest: r.hash}
	}
	id := ComputeVerifierIdentityFromMembers(mode, staged)
	return id, results[0].bytes, staged[0], nil
}

// hashAndReadTrustedMember reads the bytes of a single trusted verifier
// runtime member exactly once from the already-opened file handle,
// simultaneously hashing and capturing all bytes in one pass.
func hashAndReadTrustedMember(f fileio.File, rel string, opts verifierOpts) (string, []byte, error) {
	info := f.Info()
	if opts.checkOwnership {
		if info.UID != 0 {
			return "", nil, trustError(fmt.Sprintf("verifier member %q not owned by root", rel))
		}
		if !info.IsRegular() {
			return "", nil, trustError(fmt.Sprintf("verifier member %q is not a regular file", rel))
		}
		if info.Perm&0o022 != 0 {
			return "", nil, trustError(fmt.Sprintf("verifier member %q is group or world writable", rel))
		}
		if info.Nlink != 1 {
			return "", nil, trustError(fmt.Sprintf("verifier member %q has unexpected link count %d", rel, info.Nlink))
		}
	}
	extent := f.Size()
	if extent <= 0 || extent > verifierMaxMemberBytes {
		return "", nil, trustError(fmt.Sprintf("verifier member %q has invalid size %d", rel, extent))
	}
	// Single-pass: read, hash and capture all bytes from the same open handle.
	h := sha256.New()
	data := make([]byte, extent)
	var off int64
	for off < extent {
		step := int64(32768)
		if remain := extent - off; remain < step {
			step = remain
		}
		n, err := f.ReadAt(data[off:off+step], off)
		if n > 0 {
			h.Write(data[off : off+int64(n)])
			off += int64(n)
		} else if err == nil {
			// Zero bytes read with no error: impossible progress.
			return "", nil, trustError(fmt.Sprintf("verifier member %q zero-progress read at offset %d", rel, off))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, trustError(fmt.Sprintf("cannot read verifier member %q: %v", rel, err))
		}
	}
	if off != extent {
		return "", nil, trustError(fmt.Sprintf("verifier member %q short read: %d of %d", rel, off, extent))
	}
	return hex.EncodeToString(h.Sum(nil)), data, nil
}

// hashTrustedMember reads and hashes the bytes of a single trusted
// verifier runtime member from an already-opened file handle.
func hashTrustedMember(f fileio.File, rel string, opts verifierOpts) (string, error) {
	info := f.Info()

	// Same ownership/type/mode checks as acquisition_readiness.go:
	// UID=0, regular file, group/other not writable, nlink=1.
	if opts.checkOwnership {
		if info.UID != 0 {
			return "", trustError(fmt.Sprintf("verifier member %q not owned by root", rel))
		}
		if !info.IsRegular() {
			return "", trustError(fmt.Sprintf("verifier member %q is not a regular file", rel))
		}
		if info.Perm&0o022 != 0 {
			return "", trustError(fmt.Sprintf("verifier member %q is group or world writable", rel))
		}
		if info.Nlink != 1 {
			return "", trustError(fmt.Sprintf("verifier member %q has unexpected link count %d", rel, info.Nlink))
		}
	}

	extent := f.Size()
	if extent <= 0 || extent > verifierMaxMemberBytes {
		return "", trustError(fmt.Sprintf("verifier member %q has invalid size %d", rel, extent))
	}

	// Hash using bounded reads from the same open handle.
	h := sha256.New()
	buf := make([]byte, 32768)
	var off int64
	for off < extent {
		n, err := f.ReadAt(buf, off)
		if n > 0 {
			h.Write(buf[:n])
			off += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", trustError(fmt.Sprintf("cannot read verifier member %q: %v", rel, err))
		}
	}
	if off != extent {
		return "", trustError(fmt.Sprintf("verifier member %q short read: %d of %d", rel, off, extent))
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}
