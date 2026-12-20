package logs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

// ClassifySampleBytes is how much of a source is read before deciding whether
// it is text at all.
const ClassifySampleBytes = 8 << 10

// A source is refused when at least one rune in ten of the sample is a control
// character outside the set a log legitimately uses.
const (
	controlRatioNumerator   = 1
	controlRatioDenominator = 10
)

type encoding uint8

const (
	encUTF8 encoding = iota
	encUTF16LE
	encUTF16BE
	encUTF32LE
	encUTF32BE
)

func (e encoding) String() string {
	switch e {
	case encUTF16LE:
		return "UTF-16LE"
	case encUTF16BE:
		return "UTF-16BE"
	case encUTF32LE:
		return "UTF-32LE"
	case encUTF32BE:
		return "UTF-32BE"
	default:
		return "UTF-8"
	}
}

// decoder decodes one source in one encoding. It never substitutes U+FFFD, so
// a replacement character in the output is one the source itself encoded. A
// decoder belongs to one generation of a file; a replacement file gets a new
// one together with its own byte-order mark.
type decoder struct {
	enc   encoding
	carry []byte
}

func newDecoder(enc encoding) *decoder {
	return &decoder{enc: enc}
}

// detectBOM reports the encoding a leading byte-order mark declares and how
// many bytes it occupies. The longest mark is tested first, because the
// UTF-32LE mark starts with the UTF-16LE one.
func detectBOM(sample []byte) (encoding, int) {
	switch {
	case bytes.HasPrefix(sample, []byte{0x00, 0x00, 0xFE, 0xFF}):
		return encUTF32BE, 4
	case bytes.HasPrefix(sample, []byte{0xFF, 0xFE, 0x00, 0x00}):
		return encUTF32LE, 4
	case bytes.HasPrefix(sample, []byte{0xEF, 0xBB, 0xBF}):
		return encUTF8, 3
	case bytes.HasPrefix(sample, []byte{0xFF, 0xFE}):
		return encUTF16LE, 2
	case bytes.HasPrefix(sample, []byte{0xFE, 0xFF}):
		return encUTF16BE, 2
	default:
		return encUTF8, 0
	}
}

// classify admits a source as text and returns the decoder that will read the
// rest of it. whole reports that the sample is the entire source.
func classify(sample []byte, whole bool) (*decoder, string, error) {
	if len(sample) == 0 {
		// An empty source is text: retrieving nothing from it succeeds.
		return newDecoder(encUTF8), "", nil
	}
	enc, bomLen := detectBOM(sample)
	body := sample[bomLen:]
	if bomLen == 0 && bytes.IndexByte(body, 0x00) >= 0 {
		return nil, "", fmt.Errorf("%w: a NUL byte appears in the first %d bytes and no byte-order mark explains it",
			errors.ErrLogSourceNotTextEncoded, len(sample))
	}
	dec := newDecoder(enc)
	text, err := dec.decode(body, whole)
	if err != nil {
		return nil, "", err
	}
	if err := checkControlRatio(text); err != nil {
		return nil, "", err
	}
	return dec, text, nil
}

func (d *decoder) decode(p []byte, atEOF bool) (string, error) {
	buf := p
	if len(d.carry) > 0 {
		buf = append(append([]byte{}, d.carry...), p...)
		d.carry = nil
	}

	var (
		text string
		used int
		err  error
	)
	switch d.enc {
	case encUTF16LE, encUTF16BE:
		text, used, err = decodeUTF16(buf, d.enc == encUTF16BE)
	case encUTF32LE, encUTF32BE:
		text, used, err = decodeUTF32(buf, d.enc == encUTF32BE)
	default:
		text, used, err = decodeUTF8(buf)
	}
	if err != nil {
		return "", err
	}

	rest := buf[used:]
	if atEOF && len(rest) > 0 {
		return "", fmt.Errorf("%w: source ends with an incomplete %s sequence of %d byte(s)",
			errors.ErrLogSourceNotTextEncoded, d.enc, len(rest))
	}
	if len(rest) > 0 {
		d.carry = append([]byte{}, rest...)
	}
	return text, nil
}

func utf8SequenceLen(b byte) int {
	switch {
	case b < 0x80:
		return 1
	case b&0xE0 == 0xC0:
		return 2
	case b&0xF0 == 0xE0:
		return 3
	case b&0xF8 == 0xF0:
		return 4
	default:
		return 0
	}
}

func decodeUTF8(buf []byte) (string, int, error) {
	i := 0
	for i < len(buf) {
		size := utf8SequenceLen(buf[i])
		if size == 0 {
			return "", 0, fmt.Errorf("%w: byte %#02x at offset %d does not begin a UTF-8 sequence",
				errors.ErrLogSourceNotTextEncoded, buf[i], i)
		}
		if i+size > len(buf) {
			break
		}
		r, n := utf8.DecodeRune(buf[i : i+size])
		if r == utf8.RuneError && n <= 1 {
			return "", 0, fmt.Errorf("%w: malformed UTF-8 sequence at offset %d",
				errors.ErrLogSourceNotTextEncoded, i)
		}
		i += size
	}
	return string(buf[:i]), i, nil
}

func decodeUTF16(buf []byte, bigEndian bool) (string, int, error) {
	var out strings.Builder
	i := 0
	for i+2 <= len(buf) {
		unit := decodeUnit16(buf[i:], bigEndian)
		switch {
		case utf16.IsSurrogate(rune(unit)) && unit >= 0xD800 && unit <= 0xDBFF:
			if i+4 > len(buf) {
				return out.String(), i, nil
			}
			low := decodeUnit16(buf[i+2:], bigEndian)
			r := utf16.DecodeRune(rune(unit), rune(low))
			if r == utf8.RuneError {
				return "", 0, fmt.Errorf("%w: unpaired UTF-16 surrogate at offset %d",
					errors.ErrLogSourceNotTextEncoded, i)
			}
			out.WriteRune(r)
			i += 4
		case unit >= 0xDC00 && unit <= 0xDFFF:
			return "", 0, fmt.Errorf("%w: unpaired UTF-16 surrogate at offset %d",
				errors.ErrLogSourceNotTextEncoded, i)
		default:
			out.WriteRune(rune(unit))
			i += 2
		}
	}
	return out.String(), i, nil
}

func decodeUnit16(b []byte, bigEndian bool) uint16 {
	if bigEndian {
		return binary.BigEndian.Uint16(b)
	}
	return binary.LittleEndian.Uint16(b)
}

func decodeUTF32(buf []byte, bigEndian bool) (string, int, error) {
	var out strings.Builder
	i := 0
	for i+4 <= len(buf) {
		var v uint32
		if bigEndian {
			v = binary.BigEndian.Uint32(buf[i:])
		} else {
			v = binary.LittleEndian.Uint32(buf[i:])
		}
		if v > unicode.MaxRune || (v >= 0xD800 && v <= 0xDFFF) {
			return "", 0, fmt.Errorf("%w: code point %#x at offset %d is not a scalar value",
				errors.ErrLogSourceNotTextEncoded, v, i)
		}
		out.WriteRune(rune(v))
		i += 4
	}
	return out.String(), i, nil
}

// checkControlRatio refuses a source that is mostly control characters. The
// comparison is cross-multiplied so the ratio is exact at any sample length.
func checkControlRatio(text string) error {
	var total, controls int
	for _, r := range text {
		total++
		switch r {
		case '\t', '\n', '\r', '\f', '\v', 0x1B:
			continue
		}
		if unicode.IsControl(r) {
			controls++
		}
	}
	if total == 0 {
		return nil
	}
	if controls*controlRatioDenominator >= total*controlRatioNumerator {
		return fmt.Errorf("%w: %d of the first %d characters are control characters, and the maximum is fewer than one in %d",
			errors.ErrLogSourceNotTextEncoded, controls, total, controlRatioDenominator)
	}
	return nil
}
