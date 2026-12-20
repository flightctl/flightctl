package logs

import (
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
)

func TestSplitRenderedLines(t *testing.T) {
	testCases := []struct {
		name     string
		out      string
		maxLines int64
		want     []string
		wantErr  bool
	}{
		{name: "When the output is empty it should hold no lines", out: ""},
		{name: "When the output is terminated it should not gain a trailing empty line", out: "a\nb\n", want: []string{"a", "b"}},
		{name: "When the output is unterminated the last line should still count once", out: "a\nb", want: []string{"a", "b"}},
		{name: "When a line is blank it should be kept as content", out: "a\n\nb\n", want: []string{"a", "", "b"}},
		{name: "When a line is indented the whitespace should be kept", out: "  a  \n", want: []string{"  a  "}},
		{name: "When the line count is within the cap it should be split", out: "a\nb\n", maxLines: 2, want: []string{"a", "b"}},
		{name: "When the line count exceeds the cap it should be refused", out: "a\nb\nc\n", maxLines: 2, wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			got, err := SplitRenderedLines(tc.out, tc.maxLines)
			if tc.wantErr {
				require.ErrorIs(err, errors.ErrLogBufferExceeded)
				return
			}
			require.NoError(err)
			require.Equal(tc.want, got)
		})
	}
}

func TestSplitRenderedLinesRefusesBeforeAllocating(t *testing.T) {
	require := require.New(t)

	// Nothing but terminators is cheap in bytes and expensive to split.
	_, err := SplitRenderedLines(strings.Repeat("\n", 1000), 10)
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
	require.Contains(err.Error(), "1000 logical lines")
}

func TestTailWindow(t *testing.T) {
	lines := []string{"1", "2", "3", "4", "5"}
	testCases := []struct {
		name       string
		tailLines  int64
		lineOffset int64
		want       []string
	}{
		{name: "When only a tail is asked for it should end at the last line", tailLines: 2, want: []string{"4", "5"}},
		{name: "When an offset is given it should end that many lines earlier", tailLines: 2, lineOffset: 1, want: []string{"3", "4"}},
		{name: "When the tail exceeds the result it should start at the first line", tailLines: 10, want: lines},
		{name: "When the offset reaches the start the window should be empty", tailLines: 2, lineOffset: 5},
		{name: "When the offset passes the start the window should be empty", tailLines: 2, lineOffset: 9},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, TailWindow(lines, tc.tailLines, tc.lineOffset))
		})
	}
}

func TestHeadWindow(t *testing.T) {
	lines := []string{"1", "2", "3"}
	require := require.New(t)

	require.Equal(lines, HeadWindow(lines, 0))
	require.Equal([]string{"3"}, HeadWindow(lines, 2))
	require.Nil(HeadWindow(lines, 3), "when the offset reaches the end it should be an empty success")
	require.Nil(HeadWindow(lines, 99), "when the offset passes the end it should be an empty success")
}

func TestCapHeadLines(t *testing.T) {
	lines := []string{"1", "2", "3"}
	require := require.New(t)

	got, truncated := CapHeadLines(lines, 0)
	require.Equal(lines, got)
	require.False(truncated, "when there is no cap nothing should be reported as truncated")

	got, truncated = CapHeadLines(lines, 3)
	require.Equal(lines, got)
	require.False(truncated, "when the cap equals the result it should not be truncation")

	got, truncated = CapHeadLines(lines, 2)
	require.Equal([]string{"1", "2"}, got)
	require.True(truncated)
}

func TestWiden(t *testing.T) {
	testCases := []struct {
		name      string
		budget    int64
		got       int64
		need      int64
		maxBudget int64
		want      int64
	}{
		{name: "When nothing was yielded it should double", budget: 10, got: 0, need: 100, maxBudget: 1000, want: 20},
		{name: "When the scaled estimate is smaller it should still double", budget: 10, got: 10, need: 20, maxBudget: 1000, want: 20},
		{name: "When the scaled estimate is larger it should be taken", budget: 10, got: 10, need: 30, maxBudget: 1000, want: 30},
		{name: "When the estimate passes the ceiling it should stop at the ceiling", budget: 10, got: 1, need: 1000, maxBudget: 15, want: 15},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			next := widen(tc.budget, tc.got, tc.need, tc.maxBudget)
			require.Equal(tc.want, next)
			require.Greater(next, tc.budget, "when the budget widens it should strictly increase")
		})
	}
}

func TestArithmeticHelpers(t *testing.T) {
	require := require.New(t)

	sum, ok := addInt64(2, 3)
	require.True(ok)
	require.EqualValues(5, sum)

	_, ok = addInt64(1<<62, 1<<62)
	require.False(ok, "when the sum overflows it should be reported")

	require.EqualValues(1<<63-1, mulInt64(1<<62, 4), "when the product overflows it should saturate")
	require.EqualValues(4, ceilDivInt64(7, 2))
	require.EqualValues(7, ceilDivInt64(7, 0), "when the divisor is not positive the numerator should be returned")
}
