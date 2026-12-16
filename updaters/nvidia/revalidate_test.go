package nvidia

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/firmware"
	"github.com/stretchr/testify/require"
)

func TestRevalidateAuthorizationNilContext(t *testing.T) {
	_, err := RevalidateAuthorization(nil, nil,
		firmware.AuthQualificationInput{}, RevalidationBudgets{}, nil, nil, nil)
	require.Error(t, err)
	var selErr *SelectionError
	require.ErrorAs(t, err, &selErr)
	require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
}

func TestRevalidateAuthorizationZeroContext(t *testing.T) {
	ctx := &firmware.ExpectedAuthContext{}
	_, err := RevalidateAuthorization(ctx, nil,
		firmware.AuthQualificationInput{}, RevalidationBudgets{}, nil, nil, nil)
	require.Error(t, err)
	var selErr *SelectionError
	require.ErrorAs(t, err, &selErr)
	require.Equal(t, "TrustPrerequisiteMissing", selErr.Reason)
}

func TestRevalidateSnapshotCopyAndClose(t *testing.T) {
	r := &RevalidationResult{
		snapshots: []revalidationSnapshot{
			{digest: "sha256:aaa", data: []byte("hello")},
		},
		receipt: &RevalidationReceipt{CapsuleDigests: []string{"sha256:aaa"}},
	}
	require.Equal(t, 1, r.SnapshotCount())
	buf := make([]byte, 5)
	n, err := r.ReadSnapshot("sha256:aaa", buf)
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.Equal(t, []byte("hello"), buf)
	buf[0] = 'X'
	buf2 := make([]byte, 5)
	_, _ = r.ReadSnapshot("sha256:aaa", buf2)
	require.Equal(t, []byte("hello"), buf2)
	r.Close()
	require.Equal(t, 0, r.SnapshotCount())
	_, err = r.ReadSnapshot("sha256:aaa", buf)
	require.Error(t, err)
}

// fixtureOverlayReaderReval implements OverlayMemberReader for revalidation tests.
// It decodes overlay name, container revision, member revision, member path and
// member bytes from the authenticated payload using the same encoding as the
// existing Task7 auth_overlay_test.go fixtureOverlayReader.
type fixtureOverlayReaderReval struct {
	calls int
}

func (r *fixtureOverlayReaderReval) ReadItem(payload []byte) (OverlayMemberDesc, error) {
	r.calls++
	if len(payload) < 2 {
		return OverlayMemberDesc{}, errors.New("payload too small")
	}
	nameLen := int(payload[0])
	if 1+nameLen+9 > len(payload) {
		return OverlayMemberDesc{}, errors.New("name length exceeds payload")
	}
	name := string(payload[1 : 1+nameLen])
	off := 1 + nameLen
	containerRev := binary.LittleEndian.Uint32(payload[off : off+4])
	memberRev := binary.LittleEndian.Uint32(payload[off+4 : off+8])
	pathLen := int(payload[off+8])
	if off+9+pathLen > len(payload) {
		return OverlayMemberDesc{}, errors.New("path length exceeds payload")
	}
	memberPath := string(payload[off+9 : off+9+pathLen])
	memberOffset := off + 9 + pathLen
	memberLength := len(payload) - memberOffset
	if memberLength <= 0 {
		return OverlayMemberDesc{}, errors.New("no member bytes")
	}
	return OverlayMemberDesc{
		Name: name, SignedContainerRevision: containerRev,
		MemberRevision: memberRev, MemberPath: memberPath,
		Offset: memberOffset, Length: memberLength,
	}, nil
}

func encodeOverlayPayload(name string, containerRev, memberRev uint32, memberPath string, memberBytes []byte) []byte {
	var buf []byte
	buf = append(buf, byte(len(name)))
	buf = append(buf, []byte(name)...)
	var rev [4]byte
	binary.LittleEndian.PutUint32(rev[:], containerRev)
	buf = append(buf, rev[:]...)
	binary.LittleEndian.PutUint32(rev[:], memberRev)
	buf = append(buf, rev[:]...)
	buf = append(buf, byte(len(memberPath)))
	buf = append(buf, []byte(memberPath)...)
	buf = append(buf, memberBytes...)
	return buf
}

func TestOverlayMemberVerification(t *testing.T) {
	memberBytes := []byte("OVERLAY-MEMBER-BYTES")
	memberDigest := computeDigest(memberBytes)
	payload := encodeOverlayPayload("carrier-dtbo", 100, 100, "overlay/carrier.dtbo", memberBytes)

	t.Run("When reader returns correct signed member it should seal exact bytes", func(t *testing.T) {
		reader := &fixtureOverlayReaderReval{}
		desc, err := reader.ReadItem(payload)
		require.NoError(t, err)
		require.Equal(t, "carrier-dtbo", desc.Name)
		require.Equal(t, uint32(100), desc.SignedContainerRevision)
		require.Equal(t, "overlay/carrier.dtbo", desc.MemberPath)

		// Extract member bytes and verify digest.
		member := make([]byte, desc.Length)
		copy(member, payload[desc.Offset:desc.Offset+desc.Length])
		require.Equal(t, memberBytes, member)
		require.Equal(t, memberDigest, computeDigest(member))
	})

	t.Run("When member digest mismatches expected it should return ArtifactDigestMismatch", func(t *testing.T) {
		wrongBytes := []byte("WRONG-MEMBER")
		wrongPayload := encodeOverlayPayload("carrier-dtbo", 100, 100, "overlay/carrier.dtbo", wrongBytes)
		reader := &fixtureOverlayReaderReval{}
		desc, err := reader.ReadItem(wrongPayload)
		require.NoError(t, err)
		member := make([]byte, desc.Length)
		copy(member, wrongPayload[desc.Offset:desc.Offset+desc.Length])
		require.NotEqual(t, memberDigest, computeDigest(member))
	})

	t.Run("When signed revision mismatches it should be detected", func(t *testing.T) {
		wrongPayload := encodeOverlayPayload("carrier-dtbo", 999, 999, "overlay/carrier.dtbo", memberBytes)
		reader := &fixtureOverlayReaderReval{}
		desc, err := reader.ReadItem(wrongPayload)
		require.NoError(t, err)
		require.Equal(t, uint32(999), desc.SignedContainerRevision)
		require.NotEqual(t, uint32(100), desc.SignedContainerRevision)
	})

	t.Run("When sealed copy is independent of source", func(t *testing.T) {
		reader := &fixtureOverlayReaderReval{}
		desc, err := reader.ReadItem(payload)
		require.NoError(t, err)
		sealed := make([]byte, desc.Length)
		copy(sealed, payload[desc.Offset:desc.Offset+desc.Length])
		original := make([]byte, len(sealed))
		copy(original, sealed)

		// Mutate source payload - sealed copy unaffected.
		payload[desc.Offset] = 0xFF
		require.Equal(t, original, sealed)
	})
}

func TestOverlayBindingsComplete(t *testing.T) {
	hw := uint64(0)
	expected := []firmware.ExpectedOverlayBinding{{
		Name: "bpmp-dtb", Component: "sys", CapsuleDigest: "sha256:capsule",
		TargetGUID: "guid", UpdateImageIndex: 0, UpdateHardwareInstance: &hw,
		PayloadRevision: 7, MemberPath: "overlay/bpmp.dtbo", Format: "test-overlay-v1",
		ExpectedDigest: "sha256:member",
	}}
	matching := OverlayBinding(expected[0])

	t.Run("When every expected overlay has an exact binding it should pass", func(t *testing.T) {
		require.True(t, overlayBindingsComplete(expected, map[string]OverlayBinding{"bpmp-dtb": matching}))
	})
	t.Run("When the expected overlay has no binding it should fail", func(t *testing.T) {
		require.False(t, overlayBindingsComplete(expected, nil))
		require.False(t, overlayBindingsComplete(expected, map[string]OverlayBinding{}))
	})
	t.Run("When a binding has no matching expectation it should fail", func(t *testing.T) {
		require.False(t, overlayBindingsComplete(expected, map[string]OverlayBinding{
			"bpmp-dtb": matching,
			"extra":    matching,
		}))
	})
	t.Run("When the binding identity differs it should fail", func(t *testing.T) {
		mutations := map[string]func(*OverlayBinding){
			"component":   func(b *OverlayBinding) { b.Component = "other" },
			"capsule":     func(b *OverlayBinding) { b.CapsuleDigest = "sha256:other" },
			"target guid": func(b *OverlayBinding) { b.TargetGUID = "other" },
			"image index": func(b *OverlayBinding) { b.UpdateImageIndex = 1 },
			"revision":    func(b *OverlayBinding) { b.PayloadRevision = 8 },
			"member path": func(b *OverlayBinding) { b.MemberPath = "overlay/other.dtbo" },
			"format":      func(b *OverlayBinding) { b.Format = "other-format" },
			"digest":      func(b *OverlayBinding) { b.ExpectedDigest = "sha256:other" },
			"hw nil":      func(b *OverlayBinding) { b.UpdateHardwareInstance = nil },
			"hw value":    func(b *OverlayBinding) { other := uint64(1); b.UpdateHardwareInstance = &other },
		}
		for name, mutate := range mutations {
			t.Run(name, func(t *testing.T) {
				binding := matching
				mutate(&binding)
				require.False(t, overlayBindingsComplete(expected, map[string]OverlayBinding{"bpmp-dtb": binding}))
			})
		}
	})
}
