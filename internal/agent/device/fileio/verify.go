package fileio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
)

// VerifyAdmittedFile performs a same-handle bounded read with pre-read and
// post-read fstat on a single open File. It validates:
//   - Regular type, single hard link, no group/other write
//   - Size matches independently admitted expectedSize
//   - SHA-256 of exactly expectedSize bytes matches expectedDigest
//     ("sha256:<hex>" or bare "<hex>" format)
//   - Post-read fstat shows same dev/ino/size/mtime/nlink/type/owner
//
// budget is checked before allocation; expectedSize must not exceed it.
// Returns error if any check fails. The file is NOT closed by this function.
func VerifyAdmittedFile(f File, expectedSize int64, expectedDigest string, budget int64) error {
	if expectedSize <= 0 {
		return fmt.Errorf("admitted size %d is non-positive", expectedSize)
	}
	if expectedSize > budget {
		return fmt.Errorf("admitted size %d exceeds budget %d", expectedSize, budget)
	}

	// Pre-read fresh stat on the open descriptor.
	before, err := f.Stat()
	if err != nil {
		return fmt.Errorf("pre-read stat: %w", err)
	}
	if !before.IsRegular() {
		return fmt.Errorf("not a regular file (type %v)", before.Type)
	}
	if before.Nlink != 1 {
		return fmt.Errorf("hard link count %d != 1", before.Nlink)
	}
	if before.Perm&fs.FileMode(0o022) != 0 {
		return fmt.Errorf("writable by group or other (mode %04o)", before.Perm)
	}
	if before.Size != expectedSize {
		return fmt.Errorf("size mismatch: expected %d, got %d", expectedSize, before.Size)
	}

	// Bounded hash using ReadAt on the same handle.
	h := sha256.New()
	buf := make([]byte, 65536)
	var total int64
	for total < expectedSize {
		want := expectedSize - total
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, readErr := f.ReadAt(buf[:want], total)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read at offset %d: %w", total, readErr)
		}
	}
	if total != expectedSize {
		return fmt.Errorf("read %d bytes, expected %d", total, expectedSize)
	}

	actualHex := hex.EncodeToString(h.Sum(nil))
	// Accept both "sha256:<hex>" and bare "<hex>" formats.
	wantHex := expectedDigest
	if len(wantHex) > 7 && wantHex[:7] == "sha256:" {
		wantHex = wantHex[7:]
	}
	if actualHex != wantHex {
		return fmt.Errorf("digest mismatch: expected %s, got sha256:%s", expectedDigest, actualHex)
	}

	// Post-read fresh stat on the same descriptor.
	after, err := f.Stat()
	if err != nil {
		return fmt.Errorf("post-read stat: %w", err)
	}
	if after.Dev != before.Dev || after.Ino != before.Ino {
		return fmt.Errorf("file identity changed during read (dev/ino)")
	}
	if after.Size != before.Size {
		return fmt.Errorf("file size changed during read: %d -> %d", before.Size, after.Size)
	}
	if !after.Mtime.Equal(before.Mtime) {
		return fmt.Errorf("file mtime changed during read")
	}
	if after.Nlink != before.Nlink {
		return fmt.Errorf("file link count changed during read: %d -> %d", before.Nlink, after.Nlink)
	}
	if after.Type != before.Type || after.UID != before.UID || after.Perm != before.Perm {
		return fmt.Errorf("file metadata changed during read")
	}
	return nil
}
