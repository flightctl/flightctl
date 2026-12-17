package logs

import (
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
)

func utf16Bytes(s string, bigEndian bool, bom bool) []byte {
	var out []byte
	if bom {
		if bigEndian {
			out = append(out, 0xFE, 0xFF)
		} else {
			out = append(out, 0xFF, 0xFE)
		}
	}
	for _, unit := range utf16.Encode([]rune(s)) {
		if bigEndian {
			out = append(out, byte(unit>>8), byte(unit))
		} else {
			out = append(out, byte(unit), byte(unit>>8))
		}
	}
	return out
}

func utf32Bytes(s string, bigEndian bool) []byte {
	out := []byte{0xFF, 0xFE, 0x00, 0x00}
	if bigEndian {
		out = []byte{0x00, 0x00, 0xFE, 0xFF}
	}
	for _, r := range s {
		v := uint32(r)
		if bigEndian {
			out = append(out, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		} else {
			out = append(out, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
		}
	}
	return out
}

func TestDetectBOM(t *testing.T) {
	testCases := []struct {
		name    string
		sample  []byte
		wantEnc encoding
		wantLen int
	}{
		{name: "When no mark is present it should assume UTF-8", sample: []byte("plain"), wantEnc: encUTF8},
		{name: "When the UTF-8 mark is present it should be consumed", sample: []byte{0xEF, 0xBB, 0xBF, 'a'}, wantEnc: encUTF8, wantLen: 3},
		{name: "When the UTF-16LE mark is present it should be recognised", sample: []byte{0xFF, 0xFE, 'a', 0}, wantEnc: encUTF16LE, wantLen: 2},
		{name: "When the UTF-16BE mark is present it should be recognised", sample: []byte{0xFE, 0xFF, 0, 'a'}, wantEnc: encUTF16BE, wantLen: 2},
		{
			name:    "When the UTF-32LE mark is present it should win over the UTF-16LE prefix",
			sample:  []byte{0xFF, 0xFE, 0x00, 0x00, 'a', 0, 0, 0},
			wantEnc: encUTF32LE,
			wantLen: 4,
		},
		{name: "When the UTF-32BE mark is present it should be recognised", sample: []byte{0x00, 0x00, 0xFE, 0xFF}, wantEnc: encUTF32BE, wantLen: 4},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			enc, n := detectBOM(tc.sample)
			require.Equal(tc.wantEnc, enc)
			require.Equal(tc.wantLen, n)
		})
	}
}

func TestClassify(t *testing.T) {
	testCases := []struct {
		name     string
		sample   []byte
		whole    bool
		wantText string
		wantErr  error
	}{
		{name: "When the source is empty it should be admitted as text", sample: nil, whole: true},
		{name: "When the source is plain ASCII it should be admitted", sample: []byte("hello\nworld\n"), whole: true, wantText: "hello\nworld\n"},
		{
			name:     "When the source is UTF-16LE it should be decoded",
			sample:   utf16Bytes("hi\n", false, true),
			whole:    true,
			wantText: "hi\n",
		},
		{
			name:     "When the source is UTF-16BE it should be decoded",
			sample:   utf16Bytes("hi\n", true, true),
			whole:    true,
			wantText: "hi\n",
		},
		{name: "When the source is UTF-32LE it should be decoded", sample: utf32Bytes("hi\n", false), whole: true, wantText: "hi\n"},
		{name: "When the source is UTF-32BE it should be decoded", sample: utf32Bytes("hi\n", true), whole: true, wantText: "hi\n"},
		{
			name:    "When a NUL appears with no mark to explain it the source should be refused",
			sample:  []byte("hello\x00world"),
			whole:   true,
			wantErr: errors.ErrLogSourceNotTextEncoded,
		},
		{
			name:    "When the source is mostly control characters it should be refused",
			sample:  []byte(strings.Repeat("\x01", 10) + strings.Repeat("a", 20)),
			whole:   true,
			wantErr: errors.ErrLogSourceNotTextEncoded,
		},
		{
			name:    "When a byte begins no UTF-8 sequence the source should be refused",
			sample:  []byte{'a', 0xFF, 'b'},
			whole:   true,
			wantErr: errors.ErrLogSourceNotTextEncoded,
		},
		{
			name:    "When the whole source ends mid-sequence it should be refused",
			sample:  []byte{'a', 0xE2, 0x82},
			whole:   true,
			wantErr: errors.ErrLogSourceNotTextEncoded,
		},
		{
			name:     "When a partial read ends mid-sequence it should be carried instead",
			sample:   []byte{'a', 0xE2, 0x82},
			whole:    false,
			wantText: "a",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			_, text, err := classify(tc.sample, tc.whole)
			if tc.wantErr != nil {
				require.ErrorIs(err, tc.wantErr)
				return
			}
			require.NoError(err)
			require.Equal(tc.wantText, text)
		})
	}
}

func TestClassifyAdmitsTabsAndEscapes(t *testing.T) {
	require := require.New(t)

	_, text, err := classify([]byte("a\tb\r\n\x1b[31mred\x1b[0m\n"), true)
	require.NoError(err, "when a log uses tabs and colour escapes it should still be text")
	require.Contains(text, "red")
}

func TestDecoderCarriesAcrossReads(t *testing.T) {
	require := require.New(t)

	dec, text, err := classify([]byte("ab"), false)
	require.NoError(err)
	require.Equal("ab", text)

	// A three-byte rune arriving one byte at a time.
	euro := []byte{0xE2, 0x82, 0xAC}
	for _, b := range euro[:2] {
		got, err := dec.decode([]byte{b}, false)
		require.NoError(err)
		require.Equal("", got)
	}
	got, err := dec.decode(euro[2:], true)
	require.NoError(err)
	require.Equal("€", got)
}

func TestDecoderNeverSubstitutesReplacementCharacters(t *testing.T) {
	require := require.New(t)

	dec := newDecoder(encUTF8)
	_, err := dec.decode([]byte{0xC3, 0x28}, true)
	require.ErrorIs(err, errors.ErrLogSourceNotTextEncoded,
		"when a sequence is malformed it should be refused rather than replaced")
}

func TestDecodeUTF16RejectsUnpairedSurrogates(t *testing.T) {
	require := require.New(t)

	dec := newDecoder(encUTF16LE)
	_, err := dec.decode([]byte{0x00, 0xDC}, true)
	require.ErrorIs(err, errors.ErrLogSourceNotTextEncoded)
}

func TestDecodeUTF32RejectsNonScalarValues(t *testing.T) {
	require := require.New(t)

	dec := newDecoder(encUTF32LE)
	_, err := dec.decode([]byte{0x00, 0x00, 0x11, 0x00}, true)
	require.ErrorIs(err, errors.ErrLogSourceNotTextEncoded)
}

func TestCheckControlRatio(t *testing.T) {
	require := require.New(t)

	require.NoError(checkControlRatio(""), "when there is nothing to judge it should be admitted")
	require.NoError(checkControlRatio(strings.Repeat("a", 100)))
	require.NoError(checkControlRatio(strings.Repeat("a", 100) + strings.Repeat("\x01", 9)))
	require.Error(checkControlRatio(strings.Repeat("a", 90) + strings.Repeat("\x01", 10)))
}

func TestEncodingNames(t *testing.T) {
	require := require.New(t)
	require.Equal("UTF-8", encUTF8.String())
	require.Equal("UTF-16LE", encUTF16LE.String())
	require.Equal("UTF-16BE", encUTF16BE.String())
	require.Equal("UTF-32LE", encUTF32LE.String())
	require.Equal("UTF-32BE", encUTF32BE.String())
}
