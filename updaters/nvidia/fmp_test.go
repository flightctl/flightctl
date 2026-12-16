package nvidia_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/require"
)

// UEFI GUIDs in mixed-endian encoding for fixture construction.
var (
	fmpCapsuleGUID = [16]byte{
		0xED, 0xD5, 0xCB, 0x6D, 0x2D, 0xE8, 0x44, 0x4C,
		0xBD, 0xA1, 0x71, 0x94, 0x19, 0x9A, 0xD9, 0x2A,
	}
	pkcs7CertGUID = [16]byte{
		0x9D, 0xD2, 0xAF, 0x4A, 0xDF, 0x68, 0xEE, 0x49,
		0x8A, 0xA9, 0x34, 0x7D, 0x37, 0x56, 0x65, 0xA7,
	}
	fixtureTargetGUID = [16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10,
	}
	altTargetGUID = [16]byte{
		0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, 0xA8,
		0xA9, 0xAA, 0xAB, 0xAC, 0xAD, 0xAE, 0xAF, 0xB0,
	}
)

// --- Binary fixture helpers ---

func appendLE16(b []byte, v uint16) []byte {
	var buf [2]byte
	binary.LittleEndian.PutUint16(buf[:], v)
	return append(b, buf[:]...)
}

func appendLE32(b []byte, v uint32) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], v)
	return append(b, buf[:]...)
}

func appendLE64(b []byte, v uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	return append(b, buf[:]...)
}

func appendGUID(b []byte, g [16]byte) []byte {
	return append(b, g[:]...)
}

func appendZeros(b []byte, n int) []byte {
	return append(b, make([]byte, n)...)
}

// buildCapsuleHeader builds a 28-byte EFI_CAPSULE_HEADER.
func buildCapsuleHeader(guid [16]byte, headerSize, flags, imageSize uint32) []byte {
	b := appendGUID(nil, guid)
	b = appendLE32(b, headerSize)
	b = appendLE32(b, flags)
	b = appendLE32(b, imageSize)
	return b
}

// buildFmpHeader builds an EFI_FIRMWARE_MANAGEMENT_CAPSULE_HEADER with offsets.
func buildFmpHeader(version uint32, driverCount, payloadCount uint16, offsets []uint64) []byte {
	b := appendLE32(nil, version)
	b = appendLE16(b, driverCount)
	b = appendLE16(b, payloadCount)
	for _, off := range offsets {
		b = appendLE64(b, off)
	}
	return b
}

// buildImageHeaderV1 builds a 32-byte version 1 image header.
func buildImageHeaderV1(guid [16]byte, index uint8, imageSize, vendorCodeSize uint32) []byte {
	b := appendLE32(nil, 1) // Version
	b = appendGUID(b, guid)
	b = append(b, index)
	b = appendZeros(b, 3) // reserved
	b = appendLE32(b, imageSize)
	b = appendLE32(b, vendorCodeSize)
	return b
}

// buildImageHeaderV2 builds a 40-byte version 2 image header.
func buildImageHeaderV2(guid [16]byte, index uint8, imageSize, vendorCodeSize uint32, hwInstance uint64) []byte {
	b := buildImageHeaderV1(guid, index, imageSize, vendorCodeSize)
	// Overwrite version to 2.
	binary.LittleEndian.PutUint32(b[:4], 2)
	b = appendLE64(b, hwInstance)
	return b
}

// buildAuthHeader builds an EFI_FIRMWARE_IMAGE_AUTHENTICATION header.
// dwLength = 24 + len(pkcs7).
func buildAuthHeader(monotonicCount uint64, revision uint16, pkcs7 []byte) []byte {
	dwLength := uint32(24 + len(pkcs7))
	b := appendLE64(nil, monotonicCount) // MonotonicCount
	b = appendLE32(b, dwLength)          // dwLength
	b = appendLE16(b, revision)          // wRevision
	b = appendLE16(b, 0x0EF1)            // wCertificateType = WIN_CERT_TYPE_EFI_GUID
	b = appendGUID(b, pkcs7CertGUID)     // CertType
	b = append(b, pkcs7...)              // CertData
	return b
}

// buildPayload builds an authenticated payload with a 4-byte version header
// followed by extra bytes.
func buildPayload(version uint32, extra []byte) []byte {
	b := appendLE32(nil, version)
	return append(b, extra...)
}

// fmpItemParams describes one payload item for fixture construction.
type fmpItemParams struct {
	imgVersion     uint32
	targetGUID     [16]byte
	imageIndex     uint8
	vendorCodeSize uint32
	hwInstance     *uint64
	monotonicCount uint64
	authRevision   uint16
	pkcs7          []byte
	payloadVersion uint32
	payloadExtra   []byte
}

func defaultItemParams() fmpItemParams {
	return fmpItemParams{
		imgVersion:     1,
		targetGUID:     fixtureTargetGUID,
		imageIndex:     0,
		vendorCodeSize: 0,
		monotonicCount: 1,
		authRevision:   0x0200,
		pkcs7:          []byte{0xDE, 0xAD, 0xBE, 0xEF, 0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x01},
		payloadVersion: 42,
		payloadExtra:   []byte{0x01, 0x02, 0x03, 0x04},
	}
}

// buildItemBytes constructs the raw bytes for one payload item.
func buildItemBytes(p fmpItemParams) []byte {
	auth := buildAuthHeader(p.monotonicCount, p.authRevision, p.pkcs7)
	payload := buildPayload(p.payloadVersion, p.payloadExtra)
	imageData := append(auth, payload...)
	updateImageSize := uint32(len(imageData))

	var imgHdr []byte
	if p.imgVersion == 2 {
		hw := uint64(0)
		if p.hwInstance != nil {
			hw = *p.hwInstance
		}
		imgHdr = buildImageHeaderV2(p.targetGUID, p.imageIndex, updateImageSize, p.vendorCodeSize, hw)
	} else {
		imgHdr = buildImageHeaderV1(p.targetGUID, p.imageIndex, updateImageSize, p.vendorCodeSize)
	}

	result := append(imgHdr, imageData...)
	if p.vendorCodeSize > 0 {
		result = appendZeros(result, int(p.vendorCodeSize))
	}
	return result
}

// buildValidCapsule builds a structurally valid UEFI FMP capsule with the
// given payload items.
func buildValidCapsule(items ...fmpItemParams) []byte {
	const capsuleHeaderSize uint32 = 28

	// Build item bytes and compute offsets.
	itemData := make([][]byte, len(items))
	for i, p := range items {
		itemData[i] = buildItemBytes(p)
	}

	// FMP header: 8 bytes fixed + N*8 bytes offsets.
	fmpFixedSize := 8 + len(items)*8
	offsets := make([]uint64, len(items))
	current := uint64(fmpFixedSize)
	for i, data := range itemData {
		offsets[i] = current
		current += uint64(len(data))
	}

	fmpHdr := buildFmpHeader(1, 0, uint16(len(items)), offsets)

	// Assemble capsule body.
	body := fmpHdr
	for _, data := range itemData {
		body = append(body, data...)
	}

	totalSize := uint32(capsuleHeaderSize) + uint32(len(body))
	capsHdr := buildCapsuleHeader(fmpCapsuleGUID, capsuleHeaderSize, 0x00050000, totalSize)

	return append(capsHdr, body...)
}

func TestParseFmpCapsule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    func() []byte
		size    int64 // 0 = use len(data)
		limits  nvidia.FmpParseLimits
		wantErr bool
		errKind nvidia.FmpErrKind
		limitID string
		check   func(t *testing.T, c *nvidia.FmpCapsule)
	}{
		// --- Valid structures ---
		{
			name: "When a valid single-item v1 capsule is parsed it should extract all fields",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Equal(t, uint32(28), c.HeaderSize)
				require.Equal(t, fmpCapsuleGUID, c.CapsuleGUID)
				require.Len(t, c.Items, 1)
				item := c.Items[0]
				require.Equal(t, 0, item.FileOrdinal)
				require.Equal(t, uint8(0), item.UpdateImageIndex)
				require.Nil(t, item.UpdateHardwareInstance)
				require.Equal(t, fixtureTargetGUID, item.TargetGUID)
				require.Equal(t, uint16(0x0200), item.AuthHeaderVersion)
				require.Equal(t, uint64(1), item.MonotonicCount)
				require.Equal(t, []byte{0xDE, 0xAD, 0xBE, 0xEF, 0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x01}, item.PKCS7Bytes)
				require.Equal(t, uint32(42), item.VersionHeader)
				require.True(t, len(item.AuthenticatedPayload) >= 4)
			},
		},
		{
			name: "When a valid single-item v2 capsule is parsed it should include UpdateHardwareInstance",
			data: func() []byte {
				p := defaultItemParams()
				p.imgVersion = 2
				hw := uint64(7)
				p.hwInstance = &hw
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
				item := c.Items[0]
				require.NotNil(t, item.UpdateHardwareInstance)
				require.Equal(t, uint64(7), *item.UpdateHardwareInstance)
			},
		},
		{
			name: "When a v2 capsule has explicit zero hardware instance it should be distinct from nil",
			data: func() []byte {
				p := defaultItemParams()
				p.imgVersion = 2
				hw := uint64(0)
				p.hwInstance = &hw
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
				require.NotNil(t, c.Items[0].UpdateHardwareInstance)
				require.Equal(t, uint64(0), *c.Items[0].UpdateHardwareInstance)
			},
		},
		{
			name: "When a valid multi-item capsule is parsed it should return items in file order",
			data: func() []byte {
				p1 := defaultItemParams()
				p1.imageIndex = 3
				p1.monotonicCount = 100

				p2 := defaultItemParams()
				p2.targetGUID = altTargetGUID
				p2.imageIndex = 5
				p2.monotonicCount = 200
				p2.payloadVersion = 99

				return buildValidCapsule(p1, p2)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 2)
				require.Equal(t, 0, c.Items[0].FileOrdinal)
				require.Equal(t, uint8(3), c.Items[0].UpdateImageIndex)
				require.Equal(t, uint64(100), c.Items[0].MonotonicCount)
				require.Equal(t, fixtureTargetGUID, c.Items[0].TargetGUID)

				require.Equal(t, 1, c.Items[1].FileOrdinal)
				require.Equal(t, uint8(5), c.Items[1].UpdateImageIndex)
				require.Equal(t, uint64(200), c.Items[1].MonotonicCount)
				require.Equal(t, altTargetGUID, c.Items[1].TargetGUID)
				require.Equal(t, uint32(99), c.Items[1].VersionHeader)
			},
		},
		{
			name: "When file ordinal differs from UpdateImageIndex it should expose both independently",
			data: func() []byte {
				p := defaultItemParams()
				p.imageIndex = 42 // different from file ordinal 0
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
				require.Equal(t, 0, c.Items[0].FileOrdinal)
				require.Equal(t, uint8(42), c.Items[0].UpdateImageIndex)
			},
		},
		{
			name: "When monotonic count is a large value it should be extracted as 8-byte LE",
			data: func() []byte {
				p := defaultItemParams()
				p.monotonicCount = 0xFEDCBA9876543210
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Equal(t, uint64(0xFEDCBA9876543210), c.Items[0].MonotonicCount)
			},
		},
		{
			name: "When a zero-item capsule is parsed it should return empty items",
			data: func() []byte {
				return buildValidCapsule()
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Empty(t, c.Items)
			},
		},

		// --- Structural errors ---
		{
			name: "When the file is too small for a capsule header it should reject with structural error",
			data: func() []byte {
				return make([]byte, 20) // less than 28
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When the capsule GUID is not FMP it should reject with unsupported format",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Overwrite GUID with wrong value.
				copy(data[:16], altTargetGUID[:])
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrUnsupportedFormat,
		},
		{
			name: "When HeaderSize is less than 28 it should reject with structural error",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set HeaderSize to 20.
				binary.LittleEndian.PutUint32(data[16:20], 20)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When CapsuleImageSize does not match file size it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set CapsuleImageSize to wrong value.
				binary.LittleEndian.PutUint32(data[24:28], uint32(len(data)+100))
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When HeaderSize equals CapsuleImageSize leaving no body it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set HeaderSize = CapsuleImageSize (no body).
				binary.LittleEndian.PutUint32(data[16:20], uint32(len(data)))
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When FMP header version is not 1 it should reject with unsupported format",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set FMP version to 2 (at offset 28).
				binary.LittleEndian.PutUint32(data[28:32], 2)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrUnsupportedFormat,
		},
		{
			name: "When embedded drivers are present it should reject with driver error",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set EmbeddedDriverCount to 1 (at offset 32).
				binary.LittleEndian.PutUint16(data[32:34], 1)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrDriver,
		},
		{
			name: "When image header version is 0 it should reject with unsupported format",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Image header version is at offset after FMP header.
				// capsule header (28) + FMP header (16) = 44.
				binary.LittleEndian.PutUint32(data[44:48], 0)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrUnsupportedFormat,
		},
		{
			name: "When image header version is 3 it should reject with unsupported format",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				binary.LittleEndian.PutUint32(data[44:48], 3)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrUnsupportedFormat,
		},
		{
			name: "When wCertificateType is wrong it should reject with structural error",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// wCertificateType is at: capsule(28) + FMP(16) + imgHdr(32) + MonotonicCount(8) + dwLength(4) + wRevision(2) = 90.
				binary.LittleEndian.PutUint16(data[90:92], 0x0000)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When CertType GUID is wrong it should reject with structural error",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// CertType starts at offset 92 (90 + 2 for wCertificateType).
				copy(data[92:108], altTargetGUID[:])
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When dwLength is too small it should reject with structural error",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// dwLength at offset: capsule(28) + FMP(16) + imgHdr(32) + MonotonicCount(8) = 84.
				binary.LittleEndian.PutUint32(data[84:88], 10) // less than 24
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When auth header exceeds UpdateImageSize it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// dwLength at offset 84. Original UpdateImageSize = 50 (auth 42 + payload 8).
				// Set dwLength to 50 so authTotalSize = 8+50 = 58 > 50 = UpdateImageSize,
				// but pkcs7Size = 50 - 24 = 26, within MaxSignatureSize.
				binary.LittleEndian.PutUint32(data[84:88], 50)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When UpdateImageSize is too small for auth header it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// UpdateImageSize at: capsule(28) + FMP(16) + imgHdr offset 24 = 68.
				binary.LittleEndian.PutUint32(data[68:72], 10) // too small
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When an item offset overlaps the FMP header it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set the item offset to 0 (within FMP header).
				// Item offset list starts at capsule(28) + FMP fixed(8) = 36.
				binary.LittleEndian.PutUint64(data[36:44], 0)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When an item offset exceeds the capsule body it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Set the item offset beyond capsule body.
				binary.LittleEndian.PutUint64(data[36:44], uint64(len(data)))
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When items overlap each other it should reject",
			data: func() []byte {
				// Build a 2-item capsule, then make them overlap.
				p1 := defaultItemParams()
				p2 := defaultItemParams()
				p2.targetGUID = altTargetGUID
				data := buildValidCapsule(p1, p2)
				// Set second item offset to same as first.
				// Offset list starts at 36. Second offset at 44.
				firstOff := binary.LittleEndian.Uint64(data[36:44])
				binary.LittleEndian.PutUint64(data[44:52], firstOff)
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When item extends beyond capsule end it should reject",
			data: func() []byte {
				data := buildValidCapsule(defaultItemParams())
				// Increase UpdateImageSize to extend beyond the file.
				binary.LittleEndian.PutUint32(data[68:72], uint32(len(data)*2))
				return data
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When authenticated payload is too small for version header it should reject",
			data: func() []byte {
				// Build a capsule where payload is only 2 bytes.
				p := fmpItemParams{
					imgVersion:     1,
					targetGUID:     fixtureTargetGUID,
					imageIndex:     0,
					monotonicCount: 1,
					authRevision:   0x0200,
					pkcs7:          []byte{0xAA, 0xBB},
					payloadVersion: 0, // won't be used
					payloadExtra:   nil,
				}
				auth := buildAuthHeader(p.monotonicCount, p.authRevision, p.pkcs7)
				// payload = only 2 bytes, less than 4
				payload := []byte{0x01, 0x02}
				imageData := append(auth, payload...)
				imgHdr := buildImageHeaderV1(p.targetGUID, p.imageIndex, uint32(len(imageData)), 0)
				itemBytes := append(imgHdr, imageData...)

				// Build capsule manually.
				const capsHdrSize uint32 = 28
				fmpFixed := 8 + 1*8
				offsets := []uint64{uint64(fmpFixed)}
				fmpHdr := buildFmpHeader(1, 0, 1, offsets)
				body := append(fmpHdr, itemBytes...)
				totalSize := capsHdrSize + uint32(len(body))
				capsHdr := buildCapsuleHeader(fmpCapsuleGUID, capsHdrSize, 0x00050000, totalSize)
				return append(capsHdr, body...)
			},
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},

		// --- Limit errors ---
		{
			name: "When capsule size exceeds MaxArtifactSize it should reject with limit error",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  50, // very small
				MaxItems:         nvidia.DefaultMaxItems,
				MaxItemSize:      nvidia.DefaultMaxItemSize,
				MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
			},
			wantErr: true,
			errKind: nvidia.FmpErrLimit,
			limitID: nvidia.FmpLimitArtifactSize,
		},
		{
			name: "When capsule size is exactly at MaxArtifactSize it should accept",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: func() nvidia.FmpParseLimits {
				data := buildValidCapsule(defaultItemParams())
				return nvidia.FmpParseLimits{
					MaxArtifactSize:  int64(len(data)), // exactly at limit
					MaxItems:         nvidia.DefaultMaxItems,
					MaxItemSize:      nvidia.DefaultMaxItemSize,
					MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
				}
			}(),
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},
		{
			name: "When capsule size is one below MaxArtifactSize it should accept",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: func() nvidia.FmpParseLimits {
				data := buildValidCapsule(defaultItemParams())
				return nvidia.FmpParseLimits{
					MaxArtifactSize:  int64(len(data)) + 1,
					MaxItems:         nvidia.DefaultMaxItems,
					MaxItemSize:      nvidia.DefaultMaxItemSize,
					MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
				}
			}(),
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},
		{
			name: "When payload count exceeds MaxItems it should reject with limit error",
			data: func() []byte {
				p1 := defaultItemParams()
				p2 := defaultItemParams()
				p2.targetGUID = altTargetGUID
				return buildValidCapsule(p1, p2)
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
				MaxItems:         1, // allow only 1
				MaxItemSize:      nvidia.DefaultMaxItemSize,
				MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
			},
			wantErr: true,
			errKind: nvidia.FmpErrLimit,
			limitID: nvidia.FmpLimitItems,
		},
		{
			name: "When payload count is exactly at MaxItems it should accept",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
				MaxItems:         1,
				MaxItemSize:      nvidia.DefaultMaxItemSize,
				MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},
		{
			name: "When single item exceeds MaxItemSize it should reject with limit error",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
				MaxItems:         nvidia.DefaultMaxItems,
				MaxItemSize:      10, // very small
				MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
			},
			wantErr: true,
			errKind: nvidia.FmpErrLimit,
			limitID: nvidia.FmpLimitItemSize,
		},
		{
			name: "When item size is exactly at MaxItemSize it should accept",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: func() nvidia.FmpParseLimits {
				p := defaultItemParams()
				itemBytes := buildItemBytes(p)
				return nvidia.FmpParseLimits{
					MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
					MaxItems:         nvidia.DefaultMaxItems,
					MaxItemSize:      int64(len(itemBytes)),
					MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
				}
			}(),
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},
		{
			name: "When PKCS#7 size exceeds MaxSignatureSize it should reject with limit error",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
				MaxItems:         nvidia.DefaultMaxItems,
				MaxItemSize:      nvidia.DefaultMaxItemSize,
				MaxSignatureSize: 5, // less than the 10-byte fixture PKCS#7
			},
			wantErr: true,
			errKind: nvidia.FmpErrLimit,
			limitID: nvidia.FmpLimitSignatureSize,
		},
		{
			name: "When PKCS#7 size is exactly at MaxSignatureSize it should accept",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  nvidia.DefaultMaxArtifactSize,
				MaxItems:         nvidia.DefaultMaxItems,
				MaxItemSize:      nvidia.DefaultMaxItemSize,
				MaxSignatureSize: 10, // exactly the fixture PKCS#7 size
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},

		// --- Limit sanitization ---
		{
			name: "When all limits are zero it should use defaults and accept a valid capsule",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{}, // all zero
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},
		{
			name: "When limits exceed hard bounds it should clamp and still accept within hard limits",
			data: func() []byte {
				return buildValidCapsule(defaultItemParams())
			},
			limits: nvidia.FmpParseLimits{
				MaxArtifactSize:  1 << 40, // exceeds hard bound
				MaxItems:         10000,
				MaxItemSize:      1 << 40,
				MaxSignatureSize: 1 << 40,
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
			},
		},

		// --- Mixed v1/v2 items ---
		{
			name: "When a capsule has both v1 and v2 items it should handle both correctly",
			data: func() []byte {
				p1 := defaultItemParams() // v1, no hardware instance
				p1.imageIndex = 1

				p2 := defaultItemParams()
				p2.imgVersion = 2
				hw := uint64(42)
				p2.hwInstance = &hw
				p2.imageIndex = 2
				p2.targetGUID = altTargetGUID

				return buildValidCapsule(p1, p2)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 2)

				// v1 item: no hardware instance
				require.Nil(t, c.Items[0].UpdateHardwareInstance)
				require.Equal(t, uint8(1), c.Items[0].UpdateImageIndex)

				// v2 item: has hardware instance
				require.NotNil(t, c.Items[1].UpdateHardwareInstance)
				require.Equal(t, uint64(42), *c.Items[1].UpdateHardwareInstance)
				require.Equal(t, uint8(2), c.Items[1].UpdateImageIndex)
			},
		},

		// --- Payload extraction ---
		{
			name: "When a capsule has a large PKCS#7 blob it should extract the exact bytes",
			data: func() []byte {
				p := defaultItemParams()
				p.pkcs7 = make([]byte, 1024)
				for i := range p.pkcs7 {
					p.pkcs7[i] = byte(i % 256)
				}
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
				expected := make([]byte, 1024)
				for i := range expected {
					expected[i] = byte(i % 256)
				}
				require.Equal(t, expected, c.Items[0].PKCS7Bytes)
			},
		},
		{
			name: "When a capsule has payload with extra bytes it should return the full authenticated payload",
			data: func() []byte {
				p := defaultItemParams()
				p.payloadExtra = make([]byte, 500)
				for i := range p.payloadExtra {
					p.payloadExtra[i] = byte(i % 256)
				}
				return buildValidCapsule(p)
			},
			check: func(t *testing.T, c *nvidia.FmpCapsule) {
				require.Len(t, c.Items, 1)
				// Payload = 4 (version header) + 500 (extra) = 504 bytes.
				require.Len(t, c.Items[0].AuthenticatedPayload, 504)
			},
		},

		// --- Size/file is negative or zero ---
		{
			name: "When size is zero it should reject with structural error",
			data: func() []byte {
				return nil
			},
			size:    0,
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
		{
			name: "When size is negative it should reject with structural error",
			data: func() []byte {
				return nil
			},
			size:    -1,
			wantErr: true,
			errKind: nvidia.FmpErrStructural,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.data()
			size := tc.size
			if size == 0 && data != nil {
				size = int64(len(data))
			}
			limits := tc.limits
			if limits == (nvidia.FmpParseLimits{}) && !tc.wantErr {
				limits = nvidia.DefaultFmpParseLimits()
			}

			var r *bytes.Reader
			if data != nil {
				r = bytes.NewReader(data)
			} else {
				r = bytes.NewReader(nil)
			}

			result, err := nvidia.ParseFmpCapsule(r, size, limits)
			if tc.wantErr {
				require.Error(t, err)
				var parseErr *nvidia.FmpParseError
				require.ErrorAs(t, err, &parseErr)
				require.Equal(t, tc.errKind, parseErr.Kind, "error kind mismatch: %s", parseErr.Message)
				if tc.limitID != "" {
					require.Equal(t, tc.limitID, parseErr.LimitID, "limit ID mismatch: %s", parseErr.Message)
				}
				require.Nil(t, result)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, result)
			if tc.check != nil {
				tc.check(t, result)
			}
		})
	}
}

func TestParseFmpCapsuleArithmeticOverflow(t *testing.T) {
	t.Run("When UpdateImageSize plus UpdateVendorCodeSize overflows it should reject", func(t *testing.T) {
		p := defaultItemParams()
		p.vendorCodeSize = 0xFFFFFFFF // will overflow with any UpdateImageSize
		// Build manually since buildValidCapsule computes sizes.
		auth := buildAuthHeader(p.monotonicCount, p.authRevision, p.pkcs7)
		payload := buildPayload(p.payloadVersion, p.payloadExtra)
		imageData := append(auth, payload...)
		updateImageSize := uint32(len(imageData))

		imgHdr := buildImageHeaderV1(p.targetGUID, p.imageIndex, updateImageSize, 0xFFFFFFFF)
		itemBytes := append(imgHdr, imageData...)
		// Extend data for the declared vendor code (but limit will catch first).
		itemBytes = appendZeros(itemBytes, 100) // partial, but limit should trigger first

		fmpFixed := 8 + 1*8
		offsets := []uint64{uint64(fmpFixed)}
		fmpHdr := buildFmpHeader(1, 0, 1, offsets)
		body := append(fmpHdr, itemBytes...)
		totalSize := uint32(28) + uint32(len(body))
		capsHdr := buildCapsuleHeader(fmpCapsuleGUID, 28, 0x00050000, totalSize)
		data := append(capsHdr, body...)

		_, err := nvidia.ParseFmpCapsule(bytes.NewReader(data), int64(len(data)), nvidia.FmpParseLimits{
			MaxArtifactSize:  int64(len(data)) + 1000,
			MaxItems:         256,
			MaxItemSize:      1 << 40, // very large to not trigger item limit
			MaxSignatureSize: nvidia.DefaultMaxSignatureSize,
		})
		require.Error(t, err)
		var parseErr *nvidia.FmpParseError
		require.ErrorAs(t, err, &parseErr)
		// Either structural (overflow/extends beyond) or limit error.
		require.True(t, parseErr.Kind == nvidia.FmpErrStructural || parseErr.Kind == nvidia.FmpErrLimit,
			"expected structural or limit error, got: %v", parseErr)
	})
}

func TestDefaultFmpParseLimits(t *testing.T) {
	limits := nvidia.DefaultFmpParseLimits()
	require.Equal(t, nvidia.DefaultMaxArtifactSize, limits.MaxArtifactSize)
	require.Equal(t, nvidia.DefaultMaxItems, limits.MaxItems)
	require.Equal(t, nvidia.DefaultMaxItemSize, limits.MaxItemSize)
	require.Equal(t, nvidia.DefaultMaxSignatureSize, limits.MaxSignatureSize)
}
