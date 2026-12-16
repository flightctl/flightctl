package nvidia

import (
	"encoding/binary"
	"fmt"
	"io"
	"sort"
)

// UEFI Firmware Management Protocol (FMP) capsule parser.
//
// Parses the outer UEFI capsule structure per UEFI 2.11 §23 and extracts
// opaque authentication boundaries for each FMP payload item. The parser
// enforces local structural limits and reports local error kinds; translation
// to public error reasons (ResourceLimitExceeded, exceededBudget) happens in
// the later authentication orchestrator.
//
// Reference: https://uefi.org/specs/UEFI/2.11/23_Firmware_Update_and_Reporting.html

// efiFirmwareManagementCapsuleIDGUID is EFI_FIRMWARE_MANAGEMENT_CAPSULE_ID_GUID
// {6DCBD5ED-E82D-4C44-BDA1-7194199AD92A} in mixed-endian UEFI encoding.
var efiFirmwareManagementCapsuleIDGUID = [16]byte{
	0xED, 0xD5, 0xCB, 0x6D, // Data1 LE: 0x6DCBD5ED
	0x2D, 0xE8, // Data2 LE: 0xE82D
	0x44, 0x4C, // Data3 LE: 0x4C44
	0xBD, 0xA1, // Data4[0:2]
	0x71, 0x94, 0x19, 0x9A, 0xD9, 0x2A, // Data4[2:8]
}

// efiCertTypePKCS7GUID is EFI_CERT_TYPE_PKCS7_GUID
// {4AAFD29D-68DF-49EE-8AA9-347D375665A7} in mixed-endian UEFI encoding.
var efiCertTypePKCS7GUID = [16]byte{
	0x9D, 0xD2, 0xAF, 0x4A, // Data1 LE: 0x4AAFD29D
	0xDF, 0x68, // Data2 LE: 0x68DF
	0xEE, 0x49, // Data3 LE: 0x49EE
	0x8A, 0xA9, // Data4[0:2]
	0x34, 0x7D, 0x37, 0x56, 0x65, 0xA7, // Data4[2:8]
}

// winCertTypeEFIGUID is WIN_CERT_TYPE_EFI_GUID (0x0EF1).
const winCertTypeEFIGUID uint16 = 0x0EF1

// EFI_CAPSULE_HEADER size: 16 (GUID) + 4 (HeaderSize) + 4 (Flags) + 4 (ImageSize).
const efiCapsuleHeaderSize = 28

// Minimum WIN_CERTIFICATE_UEFI_GUID: 8 (WIN_CERTIFICATE) + 16 (CertType).
const minWinCertUEFIGUIDSize uint32 = 24

// Image header sizes per version.
const (
	imageHeaderV1Size int64 = 32 // Version + GUID + Index + reserved + ImageSize + VendorCodeSize
	imageHeaderV2Size int64 = 40 // V1 + UpdateHardwareInstance
)

// FmpErrKind classifies local parser errors. Translation to public error
// reasons happens in the later authentication orchestrator.
type FmpErrKind int

const (
	// FmpErrStructural indicates a malformed capsule structure.
	FmpErrStructural FmpErrKind = iota
	// FmpErrUnsupportedFormat indicates an unsupported header version or format.
	FmpErrUnsupportedFormat
	// FmpErrDriver indicates an embedded executable driver was found.
	FmpErrDriver
	// FmpErrLimit indicates a local parser limit was exceeded.
	FmpErrLimit
)

// FmpParseError is a local parser error with an inspectable kind and optional
// limit identifier. No API reasons, budget names, or external trust.
type FmpParseError struct {
	Kind    FmpErrKind
	LimitID string // non-empty when Kind == FmpErrLimit
	Message string
}

func (e *FmpParseError) Error() string {
	return e.Message
}

// FmpCapsule is the parsed outer structure of a UEFI FMP capsule.
type FmpCapsule struct {
	HeaderSize  uint32
	CapsuleGUID [16]byte
	Items       []FmpPayloadItem
}

// FmpPayloadItem is one FMP payload within a capsule, including its
// authentication header and the extracted content for detached verification.
type FmpPayloadItem struct {
	FileOrdinal            int     // zero-based item position in the capsule; diagnostics/layout only
	UpdateImageIndex       uint8   // UEFI image header field, not the file ordinal
	UpdateHardwareInstance *uint64 // nil if absent in the supported header; explicit zero stays distinct
	TargetGUID             [16]byte
	AuthHeaderVersion      uint16
	MonotonicCount         uint64 // original 8-byte LE count
	PKCS7Bytes             []byte // raw PKCS#7 from EFI_FIRMWARE_IMAGE_AUTHENTICATION
	AuthenticatedPayload   []byte // payload bytes following the auth header
	VersionHeader          uint32 // version from authenticated payload header
}

// FmpParseLimits are local parser limits with documented defaults and hard
// bounds. Zero or negative values are replaced with defaults; values exceeding
// hard bounds are clamped. No dependency on shared BudgetLimits or release
// descriptor keys.
type FmpParseLimits struct {
	MaxArtifactSize  int64 // total capsule file size; default 1 GiB, hard 2 GiB
	MaxItems         int   // maximum FMP payload items per capsule; default 64, hard 256
	MaxItemSize      int64 // maximum single payload item size; default 512 MiB, hard 1 GiB
	MaxSignatureSize int64 // maximum PKCS#7 signature boundary size; default 32 KiB, hard 1 MiB
}

// Local limit IDs used in FmpParseError.LimitID.
const (
	FmpLimitArtifactSize  = "maxArtifactSize"
	FmpLimitItems         = "maxItems"
	FmpLimitItemSize      = "maxItemSize"
	FmpLimitSignatureSize = "maxSignatureSize"
)

// Defaults for each limit.
const (
	DefaultMaxArtifactSize  int64 = 1 << 30 // 1 GiB
	DefaultMaxItems               = 64
	DefaultMaxItemSize      int64 = 1 << 29 // 512 MiB
	DefaultMaxSignatureSize int64 = 1 << 15 // 32 KiB
)

// Hard bounds — values cannot exceed these regardless of input.
const (
	HardMaxArtifactSize  int64 = 2 << 30 // 2 GiB
	HardMaxItems               = 256
	HardMaxItemSize      int64 = 1 << 30 // 1 GiB
	HardMaxSignatureSize int64 = 1 << 20 // 1 MiB
)

// DefaultFmpParseLimits returns the documented defaults for all parser limits.
func DefaultFmpParseLimits() FmpParseLimits {
	return FmpParseLimits{
		MaxArtifactSize:  DefaultMaxArtifactSize,
		MaxItems:         DefaultMaxItems,
		MaxItemSize:      DefaultMaxItemSize,
		MaxSignatureSize: DefaultMaxSignatureSize,
	}
}

// sanitizeLimits replaces zero/negative limits with defaults and clamps
// values exceeding hard bounds.
func sanitizeLimits(limits FmpParseLimits) FmpParseLimits {
	if limits.MaxArtifactSize <= 0 {
		limits.MaxArtifactSize = DefaultMaxArtifactSize
	} else if limits.MaxArtifactSize > HardMaxArtifactSize {
		limits.MaxArtifactSize = HardMaxArtifactSize
	}
	if limits.MaxItems <= 0 {
		limits.MaxItems = DefaultMaxItems
	} else if limits.MaxItems > HardMaxItems {
		limits.MaxItems = HardMaxItems
	}
	if limits.MaxItemSize <= 0 {
		limits.MaxItemSize = DefaultMaxItemSize
	} else if limits.MaxItemSize > HardMaxItemSize {
		limits.MaxItemSize = HardMaxItemSize
	}
	if limits.MaxSignatureSize <= 0 {
		limits.MaxSignatureSize = DefaultMaxSignatureSize
	} else if limits.MaxSignatureSize > HardMaxSignatureSize {
		limits.MaxSignatureSize = HardMaxSignatureSize
	}
	return limits
}

// readAt reads exactly len(buf) bytes from r at offset off.
func readAt(r io.ReaderAt, buf []byte, off int64) error {
	n, err := r.ReadAt(buf, off)
	if n == len(buf) {
		return nil
	}
	if err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// ParseFmpCapsule parses a UEFI FMP capsule from r (of the given size),
// enforcing local structural limits. Returns a local parser error kind
// (structural/unsupported format/driver/limit with local limit ID) on
// violations; no API reasons, budget names or external trust.
func ParseFmpCapsule(r io.ReaderAt, size int64, limits FmpParseLimits) (*FmpCapsule, error) {
	limits = sanitizeLimits(limits)

	if size <= 0 {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: "capsule size must be positive"}
	}
	if size > limits.MaxArtifactSize {
		return nil, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitArtifactSize,
			Message: fmt.Sprintf("capsule size %d exceeds limit %d", size, limits.MaxArtifactSize),
		}
	}

	// --- EFI_CAPSULE_HEADER (28 bytes) ---
	if size < efiCapsuleHeaderSize {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: "file too small for EFI_CAPSULE_HEADER"}
	}
	var hdr [efiCapsuleHeaderSize]byte
	if err := readAt(r, hdr[:], 0); err != nil {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: fmt.Sprintf("read capsule header: %v", err)}
	}

	var capsuleGUID [16]byte
	copy(capsuleGUID[:], hdr[:16])
	if capsuleGUID != efiFirmwareManagementCapsuleIDGUID {
		return nil, &FmpParseError{Kind: FmpErrUnsupportedFormat, Message: "capsule GUID is not EFI_FIRMWARE_MANAGEMENT_CAPSULE_ID_GUID"}
	}

	headerSize := binary.LittleEndian.Uint32(hdr[16:20])
	capsuleImageSize := binary.LittleEndian.Uint32(hdr[24:28])

	if headerSize < efiCapsuleHeaderSize {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("HeaderSize %d is less than minimum %d", headerSize, efiCapsuleHeaderSize),
		}
	}
	if int64(capsuleImageSize) != size {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("CapsuleImageSize %d does not match file size %d", capsuleImageSize, size),
		}
	}
	if int64(headerSize) >= size {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: "HeaderSize leaves no space for capsule body"}
	}

	capsuleBodyOff := int64(headerSize)
	capsuleBodySize := size - capsuleBodyOff

	// --- EFI_FIRMWARE_MANAGEMENT_CAPSULE_HEADER (variable) ---
	if capsuleBodySize < 8 {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: "capsule body too small for FMP header"}
	}
	var fmpHdr [8]byte
	if err := readAt(r, fmpHdr[:], capsuleBodyOff); err != nil {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: fmt.Sprintf("read FMP header: %v", err)}
	}

	fmpVersion := binary.LittleEndian.Uint32(fmpHdr[:4])
	if fmpVersion != 1 {
		return nil, &FmpParseError{
			Kind:    FmpErrUnsupportedFormat,
			Message: fmt.Sprintf("FMP header version %d is not supported (expected 1)", fmpVersion),
		}
	}

	driverCount := binary.LittleEndian.Uint16(fmpHdr[4:6])
	if driverCount > 0 {
		return nil, &FmpParseError{
			Kind:    FmpErrDriver,
			Message: fmt.Sprintf("capsule contains %d embedded executable drivers", driverCount),
		}
	}

	payloadCount := binary.LittleEndian.Uint16(fmpHdr[6:8])
	if int(payloadCount) > limits.MaxItems {
		return nil, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitItems,
			Message: fmt.Sprintf("payload count %d exceeds limit %d", payloadCount, limits.MaxItems),
		}
	}

	// Read ItemOffsetList (payloadCount × 8 bytes).
	offsetListBytes := int64(payloadCount) * 8
	fmpHeaderEnd := int64(8) + offsetListBytes // relative to capsule body
	if capsuleBodySize < fmpHeaderEnd {
		return nil, &FmpParseError{Kind: FmpErrStructural, Message: "capsule body too small for item offset list"}
	}

	offsets := make([]uint64, payloadCount)
	if payloadCount > 0 {
		buf := make([]byte, offsetListBytes)
		if err := readAt(r, buf, capsuleBodyOff+8); err != nil {
			return nil, &FmpParseError{Kind: FmpErrStructural, Message: fmt.Sprintf("read item offset list: %v", err)}
		}
		for i := range offsets {
			offsets[i] = binary.LittleEndian.Uint64(buf[i*8 : (i+1)*8])
		}
	}

	// --- Parse each payload item ---
	type itemExtent struct {
		start, end int64
	}
	extents := make([]itemExtent, 0, payloadCount)
	items := make([]FmpPayloadItem, 0, payloadCount)

	for i, off := range offsets {
		relOff := int64(off) // offset relative to capsule body start
		if relOff < 0 {
			return nil, &FmpParseError{Kind: FmpErrStructural, Message: fmt.Sprintf("item %d: offset overflow", i)}
		}
		if relOff < fmpHeaderEnd {
			return nil, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: offset %d overlaps FMP header (ends at %d)", i, off, fmpHeaderEnd),
			}
		}
		if relOff >= capsuleBodySize {
			return nil, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: offset %d exceeds capsule body size %d", i, off, capsuleBodySize),
			}
		}

		absOff := capsuleBodyOff + relOff // absolute file offset

		item, extent, err := parseFmpItem(r, i, absOff, capsuleBodyOff+capsuleBodySize, limits)
		if err != nil {
			return nil, err
		}
		extents = append(extents, itemExtent{start: relOff, end: relOff + extent})
		items = append(items, *item)
	}

	// Check for overlapping items.
	if len(extents) > 1 {
		sorted := make([]itemExtent, len(extents))
		copy(sorted, extents)
		sort.Slice(sorted, func(a, b int) bool { return sorted[a].start < sorted[b].start })
		for i := 1; i < len(sorted); i++ {
			if sorted[i].start < sorted[i-1].end {
				return nil, &FmpParseError{Kind: FmpErrStructural, Message: "overlapping FMP payload items"}
			}
		}
	}

	return &FmpCapsule{
		HeaderSize:  headerSize,
		CapsuleGUID: capsuleGUID,
		Items:       items,
	}, nil
}

// parseFmpItem parses one FMP payload item at the given absolute file offset.
// It returns the parsed item, its total byte extent (for overlap checks), and
// any error. fileEnd is the absolute offset of the capsule end.
func parseFmpItem(r io.ReaderAt, ordinal int, absOff, fileEnd int64, limits FmpParseLimits) (*FmpPayloadItem, int64, error) {
	remaining := fileEnd - absOff

	// Read image header version to determine header size.
	if remaining < 4 {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: not enough space for image header version", ordinal),
		}
	}
	var vBuf [4]byte
	if err := readAt(r, vBuf[:], absOff); err != nil {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: read image header version: %v", ordinal, err),
		}
	}
	imgVersion := binary.LittleEndian.Uint32(vBuf[:])

	var imgHdrSize int64
	switch imgVersion {
	case 1:
		imgHdrSize = imageHeaderV1Size
	case 2:
		imgHdrSize = imageHeaderV2Size
	default:
		return nil, 0, &FmpParseError{
			Kind:    FmpErrUnsupportedFormat,
			Message: fmt.Sprintf("item %d: image header version %d is not supported (expected 1 or 2)", ordinal, imgVersion),
		}
	}

	if remaining < imgHdrSize {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: not enough space for image header (need %d, have %d)", ordinal, imgHdrSize, remaining),
		}
	}

	imgHdr := make([]byte, imgHdrSize)
	if err := readAt(r, imgHdr, absOff); err != nil {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: read image header: %v", ordinal, err),
		}
	}

	var targetGUID [16]byte
	copy(targetGUID[:], imgHdr[4:20])
	imageIndex := imgHdr[20]
	updateImageSize := binary.LittleEndian.Uint32(imgHdr[24:28])
	updateVendorCodeSize := binary.LittleEndian.Uint32(imgHdr[28:32])

	var hwInstance *uint64
	if imgVersion >= 2 {
		v := binary.LittleEndian.Uint64(imgHdr[32:40])
		hwInstance = &v
	}

	// Check total item size for arithmetic overflow and limits.
	totalDataSize := int64(updateImageSize) + int64(updateVendorCodeSize)
	itemTotalSize := imgHdrSize + totalDataSize
	if totalDataSize < 0 || itemTotalSize < 0 {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: arithmetic overflow in item sizes", ordinal),
		}
	}
	if itemTotalSize > limits.MaxItemSize {
		return nil, 0, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitItemSize,
			Message: fmt.Sprintf("item %d: total size %d exceeds limit %d", ordinal, itemTotalSize, limits.MaxItemSize),
		}
	}
	if itemTotalSize > remaining {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: extends beyond capsule end (need %d, have %d)", ordinal, itemTotalSize, remaining),
		}
	}

	// --- EFI_FIRMWARE_IMAGE_AUTHENTICATION ---
	imgDataOff := absOff + imgHdrSize

	// Need at least MonotonicCount (8) + WIN_CERTIFICATE header (8) + CertType (16) = 32.
	minImgData := int64(8) + int64(minWinCertUEFIGUIDSize)
	if int64(updateImageSize) < minImgData {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: UpdateImageSize %d too small for authentication header (minimum %d)", ordinal, updateImageSize, minImgData),
		}
	}

	// Read the fixed portion: MonotonicCount + WIN_CERTIFICATE header + CertType.
	var authFixed [32]byte
	if err := readAt(r, authFixed[:], imgDataOff); err != nil {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: read auth header: %v", ordinal, err),
		}
	}

	monotonicCount := binary.LittleEndian.Uint64(authFixed[:8])
	dwLength := binary.LittleEndian.Uint32(authFixed[8:12])
	wRevision := binary.LittleEndian.Uint16(authFixed[12:14])
	wCertType := binary.LittleEndian.Uint16(authFixed[14:16])
	var certGUID [16]byte
	copy(certGUID[:], authFixed[16:32])

	if wCertType != winCertTypeEFIGUID {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: wCertificateType 0x%04X is not WIN_CERT_TYPE_EFI_GUID (0x0EF1)", ordinal, wCertType),
		}
	}
	if certGUID != efiCertTypePKCS7GUID {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: CertType is not EFI_CERT_TYPE_PKCS7_GUID", ordinal),
		}
	}
	if dwLength < minWinCertUEFIGUIDSize {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: dwLength %d is less than minimum %d", ordinal, dwLength, minWinCertUEFIGUIDSize),
		}
	}

	// PKCS#7 data: CertData within WIN_CERTIFICATE_UEFI_GUID.
	pkcs7Size := int64(dwLength) - int64(minWinCertUEFIGUIDSize)
	if pkcs7Size > limits.MaxSignatureSize {
		return nil, 0, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitSignatureSize,
			Message: fmt.Sprintf("item %d: signature size %d exceeds limit %d", ordinal, pkcs7Size, limits.MaxSignatureSize),
		}
	}

	// Check auth header fits within UpdateImageSize.
	authTotalSize := int64(8) + int64(dwLength) // MonotonicCount + WIN_CERTIFICATE_UEFI_GUID
	if authTotalSize > int64(updateImageSize) {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: auth header size %d exceeds UpdateImageSize %d", ordinal, authTotalSize, updateImageSize),
		}
	}

	// Read PKCS#7 bytes (CertData starts at fixed offset 32 from image data).
	pkcs7Bytes := make([]byte, pkcs7Size)
	if pkcs7Size > 0 {
		if err := readAt(r, pkcs7Bytes, imgDataOff+32); err != nil {
			return nil, 0, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: read PKCS#7 data: %v", ordinal, err),
			}
		}
	}

	// Read authenticated payload.
	payloadSize := int64(updateImageSize) - authTotalSize
	if payloadSize < 4 {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: authenticated payload size %d too small for version header (minimum 4)", ordinal, payloadSize),
		}
	}
	payload := make([]byte, payloadSize)
	if err := readAt(r, payload, imgDataOff+authTotalSize); err != nil {
		return nil, 0, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: read authenticated payload: %v", ordinal, err),
		}
	}

	versionHeader := binary.LittleEndian.Uint32(payload[:4])

	return &FmpPayloadItem{
		FileOrdinal:            ordinal,
		UpdateImageIndex:       imageIndex,
		UpdateHardwareInstance: hwInstance,
		TargetGUID:             targetGUID,
		AuthHeaderVersion:      wRevision,
		MonotonicCount:         monotonicCount,
		PKCS7Bytes:             pkcs7Bytes,
		AuthenticatedPayload:   payload,
		VersionHeader:          versionHeader,
	}, itemTotalSize, nil
}
