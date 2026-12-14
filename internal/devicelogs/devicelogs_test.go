package devicelogs

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFormatTimestamp(t *testing.T) {
	testCases := []struct {
		name string
		in   time.Time
		want string
	}{
		{
			name: "When the instant is UTC it should be rendered at microsecond resolution",
			in:   time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC),
			want: "2026-11-17T09:00:00.000000Z",
		},
		{
			name: "When the instant carries an offset it should be converted to UTC",
			in:   time.Date(2026, 11, 17, 4, 0, 0, 0, time.FixedZone("EST", -5*60*60)),
			want: "2026-11-17T09:00:00.000000Z",
		},
		{
			name: "When the instant carries sub-microsecond digits they should be discarded",
			in:   time.Date(2026, 11, 17, 9, 0, 0, 1500, time.UTC),
			want: "2026-11-17T09:00:00.000001Z",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, FormatTimestamp(tc.in))
		})
	}
}

func TestParseTimestamp(t *testing.T) {
	testCases := []struct {
		name    string
		raw     string
		want    time.Time
		wantErr bool
	}{
		{
			name: "When the instant is a UTC microsecond instant it should be accepted",
			raw:  "2026-11-17T09:00:00.000000Z",
			want: time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC),
		},
		{
			name:    "When the instant carries a numeric offset it should be refused",
			raw:     "2026-11-17T04:00:00.000000-05:00",
			wantErr: true,
		},
		{name: "When the fractional part is missing it should be refused", raw: "2026-11-17T09:00:00Z", wantErr: true},
		{name: "When the fractional part is finer than a microsecond it should be refused", raw: "2026-11-17T09:00:00.0000001Z", wantErr: true},
		{name: "When the instant is prose it should be refused", raw: "yesterday", wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			got, err := ParseTimestamp("sinceTime", tc.raw)
			if tc.wantErr {
				require.Error(err)
				require.Contains(err.Error(), "sinceTime")
				return
			}
			require.NoError(err)
			require.True(tc.want.Equal(got))
		})
	}
}

func TestTimestampRoundTrip(t *testing.T) {
	require := require.New(t)

	want := time.Date(2026, 11, 17, 9, 30, 15, 123456000, time.UTC)
	got, err := ParseTimestamp("untilTime", FormatTimestamp(want))
	require.NoError(err)
	require.True(want.Equal(got))
}

func TestTrim(t *testing.T) {
	require := require.New(t)

	require.Equal("short", Trim("short"))

	long := strings.Repeat("x", 100)
	got := Trim(long)
	require.Less(len(got), len(long))
	require.True(strings.HasSuffix(got, "..."))

	multibyte := strings.Repeat("é", 40)
	require.True(strings.ToValidUTF8(Trim(multibyte), "�") == Trim(multibyte),
		"when the cut lands inside a rune the result should still be valid UTF-8")
}
