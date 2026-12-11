package logs

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

// ClassifySampleBytes is how much of a source's start is read to decide
// whether it is text at all.
//
// It is a sample and not a guarantee: a file whose first 8 KiB are clean text
// and whose remainder is not stops the retrieval when the bad bytes are read,
// so classification is the admission check and the streaming validation below
// is what actually holds for the whole source.
const ClassifySampleBytes = 8 << 10

// controlRatioDenominator and controlRatioNumerator express the admission
// threshold: a sample whose non-exempt control characters reach one tenth of
// its runes is not text.
//
// The ratio is compared without dividing, so a short sample is judged by the
// same rule as a long one and no rounding decides the outcome.
const (
	controlRatioNumerator   = 1
	controlRatioDenominator = 10
)

// encoding is one of the source encodings this agent decodes. Every one other
// than UTF-8 is recognised from a byte-order mark and from nothing else: a
// UTF-16 file with no BOM is a stream full of NUL bytes, and guessing at it
// from the shape of its contents would admit binary files that happen to
// alternate.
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

// detectBOM reads a byte-order mark off the front of a sample and returns the
// encoding it names together with the mark's length in bytes. A source with no
// mark is read as UTF-8 and nothing is stripped.
//
// The four-byte marks are tested first because the UTF-32LE mark begins with
// the whole UTF-16LE one: "FF FE 00 00" is a well-formed UTF-16LE sequence as
// well (a mark followed by U+0000), and preferring the longer match is the
// conventional reading. A source genuinely beginning with a UTF-16LE mark and
// a NUL has a NUL in its first code point, which the control-character rule
// below rejects whichever way it is read.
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

// decoder converts one generation's source bytes into UTF-8, strictly.
//
// Strictly is the whole point. Nothing here ever substitutes U+FFFD for input
// it cannot read: a replacement character in the output is one the source
// encoded, and malformed input is an error that ends the retrieval with
// ErrLogSourceNotTextEncoded. A decoder that substituted would turn a binary
// file into a page of valid-looking text and a caller could not tell the
// difference.
//
// A sequence split across a read boundary is carried, not rejected. The carry
// is bounded by the longest sequence any supported encoding has -- four bytes
// for UTF-8 and UTF-32, four for a UTF-16 surrogate pair -- so it is never a
// place unbounded input can accumulate.
//
// A decoder belongs to one generation of one file. A replacement gets a new
// one, built from its own byte-order mark, rather than this one reset: an
// incomplete sequence belongs to the file it came from and must never be
// completed with bytes from the file that replaced it.
type decoder struct {
	enc   encoding
	carry []byte
}

func newDecoder(enc encoding) *decoder { return &decoder{enc: enc} }

// decode returns the UTF-8 form of p, carrying any trailing incomplete
// sequence into the next call. atEOF reports that no more bytes of this
// generation will arrive, which turns a carried partial sequence from a
// legitimate boundary into malformed input.
func (d *decoder) decode(p []byte, atEOF bool) (string, error) {
	buf := p
	if len(d.carry) > 0 {
		buf = append(append(make([]byte, 0, len(d.carry)+len(p)), d.carry...), p...)
	}

	var out string
	var used int
	var err error
	switch d.enc {
	case encUTF16LE, encUTF16BE:
		out, used, err = decodeUTF16(buf, d.enc == encUTF16BE)
	case encUTF32LE, encUTF32BE:
		out, used, err = decodeUTF32(buf, d.enc == encUTF32BE)
	default:
		out, used, err = decodeUTF8(buf)
	}
	if err != nil {
		return "", err
	}

	rest := buf[used:]
	if atEOF && len(rest) > 0 {
		return "", fmt.Errorf("%w: source ends with an incomplete %s sequence of %d byte(s)",
			errors.ErrLogSourceNotTextEncoded, d.enc, len(rest))
	}
	d.carry = append(d.carry[:0], rest...)
	return out, nil
}

// decodeUTF8 validates buf and returns the longest prefix that is complete,
// well-formed UTF-8, together with how many bytes that prefix occupies.
//
// It does not use utf8.Valid, because that answers one question with two
// meanings: a truncated final rune and a malformed one are both "not valid",
// and the first is an ordinary read boundary while the second ends the
// retrieval. The leading byte announces the sequence length, so the two are
// told apart by whether the announced length is present.
//
// A U+FFFD the source actually encoded decodes as a three-byte rune and is
// ordinary content. Only a leading byte that announces nothing, or a sequence
// the standard decoder rejects as overlong, out of range or surrogate, is
// malformed.
func decodeUTF8(buf []byte) (string, int, error) {
	i := 0
	for i < len(buf) {
		size := utf8SequenceLen(buf[i])
		if size == 0 {
			return "", 0, fmt.Errorf("%w: byte %#02x at offset %d does not begin a UTF-8 sequence",
				errors.ErrLogSourceNotTextEncoded, buf[i], i)
		}
		if i+size > len(buf) {
			// Announced but not yet present: a read boundary, not a fault.
			break
		}
		if r, n := utf8.DecodeRune(buf[i : i+size]); r == utf8.RuneError && n <= 1 {
			return "", 0, fmt.Errorf("%w: malformed UTF-8 sequence at offset %d",
				errors.ErrLogSourceNotTextEncoded, i)
		}
		i += size
	}
	return string(buf[:i]), i, nil
}

// utf8SequenceLen returns the total length the leading byte b announces, or 0
// when b cannot begin a sequence -- which covers both continuation bytes
// appearing where a leader was due and the never-valid 0xF8..0xFF range.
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

// decodeUTF16 transcodes whole code units, pairing surrogates. An odd trailing
// byte, or a high surrogate whose partner has not arrived, is carried; a low
// surrogate with no high one before it, or a high surrogate followed by
// something that is not a low one, is malformed.
func decodeUTF16(buf []byte, bigEndian bool) (string, int, error) {
	var out strings.Builder
	i := 0
	for i+2 <= len(buf) {
		u := uint16(buf[i+1])<<8 | uint16(buf[i])
		if bigEndian {
			u = uint16(buf[i])<<8 | uint16(buf[i+1])
		}
		switch {
		case u >= 0xD800 && u <= 0xDBFF:
			if i+4 > len(buf) {
				// The low half has not arrived yet.
				return out.String(), i, nil
			}
			low := uint16(buf[i+3])<<8 | uint16(buf[i+2])
			if bigEndian {
				low = uint16(buf[i+2])<<8 | uint16(buf[i+3])
			}
			if low < 0xDC00 || low > 0xDFFF {
				return "", 0, fmt.Errorf("%w: UTF-16 high surrogate %#04x at offset %d is followed by %#04x, which is not a low surrogate",
					errors.ErrLogSourceNotTextEncoded, u, i, low)
			}
			out.WriteRune(utf16.DecodeRune(rune(u), rune(low)))
			i += 4
		case u >= 0xDC00 && u <= 0xDFFF:
			return "", 0, fmt.Errorf("%w: unpaired UTF-16 low surrogate %#04x at offset %d",
				errors.ErrLogSourceNotTextEncoded, u, i)
		default:
			out.WriteRune(rune(u))
			i += 2
		}
	}
	return out.String(), i, nil
}

// decodeUTF32 transcodes whole code points. A value above the Unicode maximum,
// or one in the surrogate range -- which UTF-32 may not encode -- is malformed
// rather than replaced.
func decodeUTF32(buf []byte, bigEndian bool) (string, int, error) {
	var out strings.Builder
	i := 0
	for i+4 <= len(buf) {
		var v uint32
		if bigEndian {
			v = uint32(buf[i])<<24 | uint32(buf[i+1])<<16 | uint32(buf[i+2])<<8 | uint32(buf[i+3])
		} else {
			v = uint32(buf[i+3])<<24 | uint32(buf[i+2])<<16 | uint32(buf[i+1])<<8 | uint32(buf[i])
		}
		if v > unicode.MaxRune || (v >= 0xD800 && v <= 0xDFFF) {
			return "", 0, fmt.Errorf("%w: UTF-32 code point %#08x at offset %d is not a scalar value",
				errors.ErrLogSourceNotTextEncoded, v, i)
		}
		out.WriteRune(rune(v))
		i += 4
	}
	return out.String(), i, nil
}

// classify decides whether a source is text from its first sample, and returns
// the decoder to read the rest of it with and the decoded sample itself, so
// the bytes are not read or transcoded twice.
//
// whole reports that the sample is the entire source. It is what separates a
// trailing partial sequence that the next read completes from one that nothing
// ever will.
func classify(sample []byte, whole bool) (*decoder, string, error) {
	if len(sample) == 0 {
		// An empty source is text. It has no content, which is a successful
		// retrieval of nothing rather than a source that cannot be read.
		return newDecoder(encUTF8), "", nil
	}

	enc, bomLen := detectBOM(sample)
	body := sample[bomLen:]

	// A NUL with no mark to explain it is the binary signal. It is not applied
	// to a source whose mark was recognised, because UTF-16 and UTF-32 encode
	// ordinary characters with NUL bytes by construction; there the
	// control-character rule below is what rejects a decoded NUL.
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

// checkControlRatio rejects a sample too dense in control characters to be
// log text.
//
// The exempt set is the whitespace and escape characters logs legitimately
// carry: tab, newline, carriage return, form feed, vertical tab and the escape
// that begins an ANSI colour sequence. Everything else in the C0 and C1
// control ranges counts, including a decoded NUL, which is how a UTF-16 source
// full of them is caught after its mark exempted it from the byte-level check.
func checkControlRatio(text string) error {
	var total, controls int
	for _, r := range text {
		total++
		if isExemptControl(r) {
			continue
		}
		if unicode.IsControl(r) {
			controls++
		}
	}
	if total == 0 {
		return nil
	}
	// controls/total >= 1/10, compared by cross-multiplication so the
	// threshold is exact for every sample length.
	if controls*controlRatioDenominator >= total*controlRatioNumerator {
		return fmt.Errorf("%w: %d of the first %d characters are control characters, and the maximum is fewer than one in %d",
			errors.ErrLogSourceNotTextEncoded, controls, total, controlRatioDenominator)
	}
	return nil
}

func isExemptControl(r rune) bool {
	switch r {
	case '\t', '\n', '\r', '\f', '\v', 0x1B:
		return true
	default:
		return false
	}
}
