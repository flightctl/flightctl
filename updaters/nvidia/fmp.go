package nvidia

import (
	"encoding/binary"
	"fmt"
	"io"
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

// winCertRevision20 is WIN_CERT_REVISION_2_0, the only revision defined for
// WIN_CERTIFICATE_UEFI_GUID.
const winCertRevision20 uint16 = 0x0200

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
// Each PKCS7Bytes and AuthenticatedPayload slice is an independently allocated
// copy read from the ReaderAt; the caller owns these buffers.
type FmpPayloadItem struct {
	FileOrdinal            int     // zero-based item position in the capsule; diagnostics/layout only
	ImageHeaderVersion     uint32  // EFI_FIRMWARE_MANAGEMENT_CAPSULE_IMAGE_HEADER version (1 or 2)
	UpdateImageIndex       uint8   // UEFI image header field, not the file ordinal
	UpdateHardwareInstance *uint64 // nil if absent in the supported header; explicit zero stays distinct
	TargetGUID             [16]byte
	AuthHeaderVersion      uint16
	MonotonicCount         uint64 // original 8-byte LE count
	PKCS7Bytes             []byte // raw PKCS#7 from EFI_FIRMWARE_IMAGE_AUTHENTICATION
	AuthenticatedPayload   []byte // opaque payload bytes following the auth header; no vendor interpretation
}

// FormatGUID converts a UEFI mixed-endian GUID to the standard
// xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx string representation.
func FormatGUID(g [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.LittleEndian.Uint32(g[0:4]),
		binary.LittleEndian.Uint16(g[4:6]),
		binary.LittleEndian.Uint16(g[6:8]),
		g[8:10],
		g[10:16])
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

// validatedItemMeta holds pre-validated structural metadata for one FMP
// payload item. Computed during the validation pass before any variable-length
// buffer allocation.
type validatedItemMeta struct {
	ordinal        int
	imgVersion     uint32
	targetGUID     [16]byte
	imageIndex     uint8
	hwInstance     *uint64
	monotonicCount uint64
	wRevision      uint16
	pkcs7Off       int64 // absolute file offset of PKCS#7 CertData
	pkcs7Size      int64
	payloadOff     int64 // absolute file offset of authenticated payload
	payloadSize    int64
}

// ParseFmpCapsule parses a UEFI FMP capsule from r (of the given size),
// enforcing local structural limits. Returns a local parser error kind
// (structural/unsupported format/driver/limit with local limit ID) on
// violations; no API reasons, budget names or external trust.
//
// Item offsets are validated in ascending order per UEFI 2.11 §23 and each
// item's declared extent is bounded by the next offset (or capsule end)
// before any variable-length allocation.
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

	// --- Validate item offsets: ascending order per UEFI 2.11 §23 ---
	for i, off := range offsets {
		relOff := int64(off)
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
		if i > 0 && off <= offsets[i-1] {
			return nil, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: offset %d is not ascending from previous offset %d", i, off, offsets[i-1]),
			}
		}
	}

	// Compute available extent for each item, bounded by the next item's
	// offset or the capsule body end.
	itemBounds := make([]int64, payloadCount)
	for i := range offsets {
		if i+1 < len(offsets) {
			itemBounds[i] = int64(offsets[i+1]) - int64(offsets[i])
		} else {
			itemBounds[i] = capsuleBodySize - int64(offsets[i])
		}
	}

	// --- Phase 1: Validate all item metadata (small fixed-size reads only) ---
	metas := make([]validatedItemMeta, payloadCount)
	for i, off := range offsets {
		absOff := capsuleBodyOff + int64(off)
		meta, err := validateItemMeta(r, i, absOff, itemBounds[i], limits)
		if err != nil {
			return nil, err
		}
		metas[i] = *meta
	}

	// --- Phase 2: Materialize variable-length data from validated metadata ---
	items := make([]FmpPayloadItem, payloadCount)
	for i := range metas {
		item, err := materializeItem(r, &metas[i])
		if err != nil {
			return nil, err
		}
		items[i] = *item
	}

	return &FmpCapsule{
		HeaderSize:  headerSize,
		CapsuleGUID: capsuleGUID,
		Items:       items,
	}, nil
}

// validateItemMeta reads one FMP payload item's fixed-size headers, validates
// all structural metadata, ranges and limits, and returns the validated
// metadata without allocating any variable-length buffers. available is the
// maximum byte extent for this item (bounded by the next item offset or
// capsule body end).
func validateItemMeta(r io.ReaderAt, ordinal int, absOff, available int64, limits FmpParseLimits) (*validatedItemMeta, error) {
	// Read image header version to determine header size.
	if available < 4 {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: not enough space for image header version", ordinal),
		}
	}
	var vBuf [4]byte
	if err := readAt(r, vBuf[:], absOff); err != nil {
		return nil, &FmpParseError{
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
		return nil, &FmpParseError{
			Kind:    FmpErrUnsupportedFormat,
			Message: fmt.Sprintf("item %d: image header version %d is not supported (expected 1 or 2)", ordinal, imgVersion),
		}
	}

	if available < imgHdrSize {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: not enough space for image header (need %d, have %d)", ordinal, imgHdrSize, available),
		}
	}

	imgHdr := make([]byte, imgHdrSize)
	if err := readAt(r, imgHdr, absOff); err != nil {
		return nil, &FmpParseError{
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
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: arithmetic overflow in item sizes", ordinal),
		}
	}
	if itemTotalSize > limits.MaxItemSize {
		return nil, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitItemSize,
			Message: fmt.Sprintf("item %d: total size %d exceeds limit %d", ordinal, itemTotalSize, limits.MaxItemSize),
		}
	}
	if itemTotalSize > available {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: declared extent %d exceeds available %d", ordinal, itemTotalSize, available),
		}
	}

	// --- EFI_FIRMWARE_IMAGE_AUTHENTICATION ---
	imgDataOff := absOff + imgHdrSize

	// Need at least MonotonicCount (8) + WIN_CERTIFICATE fixed header (8) + CertType (16) = 32.
	minImgData := int64(8) + int64(minWinCertUEFIGUIDSize)
	if int64(updateImageSize) < minImgData {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: UpdateImageSize %d too small for authentication header (minimum %d)", ordinal, updateImageSize, minImgData),
		}
	}

	// Read the fixed portion: MonotonicCount + WIN_CERTIFICATE header + CertType.
	var authFixed [32]byte
	if err := readAt(r, authFixed[:], imgDataOff); err != nil {
		return nil, &FmpParseError{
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
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: wCertificateType 0x%04X is not WIN_CERT_TYPE_EFI_GUID (0x0EF1)", ordinal, wCertType),
		}
	}
	if wRevision != winCertRevision20 {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: wRevision 0x%04X is not WIN_CERT_REVISION_2_0 (0x0200)", ordinal, wRevision),
		}
	}
	if certGUID != efiCertTypePKCS7GUID {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: CertType is not EFI_CERT_TYPE_PKCS7_GUID", ordinal),
		}
	}
	if dwLength < minWinCertUEFIGUIDSize {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: dwLength %d is less than minimum %d", ordinal, dwLength, minWinCertUEFIGUIDSize),
		}
	}

	// PKCS#7 data: CertData within WIN_CERTIFICATE_UEFI_GUID.
	pkcs7Size := int64(dwLength) - int64(minWinCertUEFIGUIDSize)
	if pkcs7Size > limits.MaxSignatureSize {
		return nil, &FmpParseError{
			Kind: FmpErrLimit, LimitID: FmpLimitSignatureSize,
			Message: fmt.Sprintf("item %d: signature size %d exceeds limit %d", ordinal, pkcs7Size, limits.MaxSignatureSize),
		}
	}

	// Check auth header fits within UpdateImageSize.
	authTotalSize := int64(8) + int64(dwLength) // MonotonicCount + WIN_CERTIFICATE_UEFI_GUID
	if authTotalSize > int64(updateImageSize) {
		return nil, &FmpParseError{
			Kind:    FmpErrStructural,
			Message: fmt.Sprintf("item %d: auth header size %d exceeds UpdateImageSize %d", ordinal, authTotalSize, updateImageSize),
		}
	}

	// Authenticated payload is opaque; size may be zero.
	payloadSize := int64(updateImageSize) - authTotalSize

	return &validatedItemMeta{
		ordinal:        ordinal,
		imgVersion:     imgVersion,
		targetGUID:     targetGUID,
		imageIndex:     imageIndex,
		hwInstance:     hwInstance,
		monotonicCount: monotonicCount,
		wRevision:      wRevision,
		pkcs7Off:       imgDataOff + 32, // CertData starts after fixed 32-byte auth prefix
		pkcs7Size:      pkcs7Size,
		payloadOff:     imgDataOff + authTotalSize,
		payloadSize:    payloadSize,
	}, nil
}

// materializeItem allocates and reads the variable-length PKCS#7 and
// authenticated payload data for a previously validated item.
func materializeItem(r io.ReaderAt, meta *validatedItemMeta) (*FmpPayloadItem, error) {
	pkcs7Bytes := make([]byte, meta.pkcs7Size)
	if meta.pkcs7Size > 0 {
		if err := readAt(r, pkcs7Bytes, meta.pkcs7Off); err != nil {
			return nil, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: read PKCS#7 data: %v", meta.ordinal, err),
			}
		}
	}

	payload := make([]byte, meta.payloadSize)
	if meta.payloadSize > 0 {
		if err := readAt(r, payload, meta.payloadOff); err != nil {
			return nil, &FmpParseError{
				Kind:    FmpErrStructural,
				Message: fmt.Sprintf("item %d: read authenticated payload: %v", meta.ordinal, err),
			}
		}
	}

	return &FmpPayloadItem{
		FileOrdinal:            meta.ordinal,
		ImageHeaderVersion:     meta.imgVersion,
		UpdateImageIndex:       meta.imageIndex,
		UpdateHardwareInstance: meta.hwInstance,
		TargetGUID:             meta.targetGUID,
		AuthHeaderVersion:      meta.wRevision,
		MonotonicCount:         meta.monotonicCount,
		PKCS7Bytes:             pkcs7Bytes,
		AuthenticatedPayload:   payload,
	}, nil
}
