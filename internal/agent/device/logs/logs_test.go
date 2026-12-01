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
		expected []string
	}{
		{
			name:     "When the output is empty it should yield no lines",
			out:      "",
			expected: nil,
		},
		{
			name:     "When the output is a single terminated line it should yield one line",
			out:      "alpha\n",
			expected: []string{"alpha"},
		},
		{
			name:     "When the final line is unterminated it should still count as one line",
			out:      "alpha\nbeta",
			expected: []string{"alpha", "beta"},
		},
		{
			name:     "When an entry's rendered block contains a blank line it should count that line",
			out:      "alpha\n\nbeta\n",
			expected: []string{"alpha", "", "beta"},
		},
		{
			name:     "When the output is a lone newline it should yield one empty line",
			out:      "\n",
			expected: []string{""},
		},
		{
			name:     "When a line is indented it should not be trimmed",
			out:      "  alpha  \n",
			expected: []string{"  alpha  "},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			lines, err := SplitRenderedLines(tc.out, 0)
			require.NoError(err)
			require.Equal(tc.expected, lines)

			// The same split under a ceiling that exactly admits it must be
			// byte-identical: the bound rejects, it never trims.
			bounded, err := SplitRenderedLines(tc.out, len(tc.expected))
			if len(tc.expected) == 0 {
				require.NoError(err)
				require.Nil(bounded)
				return
			}
			require.NoError(err)
			require.Equal(tc.expected, bounded)
		})
	}
}

func TestSplitRenderedLinesBound(t *testing.T) {
	testCases := []struct {
		name          string
		out           string
		maxLines      int
		expected      []string
		expectedError bool
	}{
		{
			name:     "When the line count is below the ceiling it should split",
			out:      "a\nb\nc\n",
			maxLines: 4,
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "When the line count is exactly the ceiling it should still split",
			out:      "a\nb\nc\n",
			maxLines: 3,
			expected: []string{"a", "b", "c"},
		},
		{
			name:          "When the line count is one over the ceiling it should refuse",
			out:           "a\nb\nc\n",
			maxLines:      2,
			expectedError: true,
		},
		{
			name:          "When an unterminated final line crosses the ceiling it should refuse",
			out:           "a\nb\nc",
			maxLines:      2,
			expectedError: true,
		},
		{
			name:     "When blank lines make up the count they should count as lines",
			out:      "\n\n\n",
			maxLines: 3,
			expected: []string{"", "", ""},
		},
		{
			name:          "When a buffer of nothing but terminators exceeds the ceiling it should refuse",
			out:           strings.Repeat("\n", 4096),
			maxLines:      4095,
			expectedError: true,
		},
		{
			name:     "When the ceiling is zero it should be unbounded",
			out:      strings.Repeat("\n", 4096),
			maxLines: 0,
			expected: make([]string, 4096),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			lines, err := SplitRenderedLines(tc.out, tc.maxLines)
			if tc.expectedError {
				require.ErrorIs(err, errors.ErrLogBufferExceeded)
				require.Nil(lines, "a refused split must not hand back the lines it would have allocated")
				return
			}
			require.NoError(err)
			require.Equal(tc.expected, lines)
		})
	}
}

func TestTailWindow(t *testing.T) {
	lines := []string{"1", "2", "3", "4", "5"}

	testCases := []struct {
		name       string
		tailLines  int64
		lineOffset int64
		expected   []string
	}{
		{
			name:      "When no offset is given it should return the most recent lines",
			tailLines: 2,
			expected:  []string{"4", "5"},
		},
		{
			name:       "When the offset equals the window it should return the page before",
			tailLines:  2,
			lineOffset: 2,
			expected:   []string{"2", "3"},
		},
		{
			name:       "When the window runs past the start it should return what exists rather than pad",
			tailLines:  4,
			lineOffset: 3,
			expected:   []string{"1", "2"},
		},
		{
			name:      "When the window is larger than the result it should return the whole result",
			tailLines: 50,
			expected:  lines,
		},
		{
			name:       "When the offset is at the end of the result it should return nothing",
			tailLines:  2,
			lineOffset: 5,
			expected:   nil,
		},
		{
			name:       "When the offset is beyond the end of the result it should return nothing",
			tailLines:  2,
			lineOffset: 99,
			expected:   nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.New(t).Equal(tc.expected, TailWindow(lines, tc.tailLines, tc.lineOffset))
		})
	}
}

func TestHeadWindow(t *testing.T) {
	lines := []string{"1", "2", "3"}

	testCases := []struct {
		name       string
		lineOffset int64
		expected   []string
	}{
		{
			name:       "When the offset is zero it should return the whole result",
			lineOffset: 0,
			expected:   lines,
		},
		{
			name:       "When an offset is given it should skip that many lines from the head",
			lineOffset: 2,
			expected:   []string{"3"},
		},
		{
			name:       "When the offset is at the end it should return nothing",
			lineOffset: 3,
			expected:   nil,
		},
		{
			name:       "When the offset is beyond the end it should return nothing rather than fail",
			lineOffset: 10,
			expected:   nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.New(t).Equal(tc.expected, HeadWindow(lines, tc.lineOffset))
		})
	}
}

func TestWiden(t *testing.T) {
	require := require.New(t)

	// A budget that produced nothing still has to make progress.
	require.Equal(int64(20), widen(10, 0, 100, 1000))
	// One line per entry: the projection and the doubling floor agree.
	require.Equal(int64(20), widen(10, 10, 20, 1000))
	// Three lines per entry: the projection overtakes the doubling floor only
	// once the shortfall is worse than a factor of two.
	require.Equal(int64(30), widen(10, 10, 30, 1000))
	// The cap is never exceeded.
	require.Equal(int64(15), widen(10, 1, 1000, 15))
	// Every step strictly increases, so the loop cannot spin.
	for _, budget := range []int64{1, 2, 7, 1000} {
		require.Greater(widen(budget, budget, budget+1, 1<<40), budget)
	}
}
