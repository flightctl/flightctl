package logs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

// newTestFile builds a retriever confined to a throwaway root, so the
// containment rules can be exercised without the compiled-in one.
func newTestFile(t *testing.T, opts ...FileOption) (*File, string) {
	t.Helper()
	root := t.TempDir()
	f := NewFile(log.NewPrefixLogger("test"), opts...)
	f.roots = []string{root}
	return f, root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// collect records every chunk a retrieval emits.
type collector struct {
	chunks []Chunk
	err    error
	after  int
}

func (c *collector) sink(chunk Chunk) error {
	c.chunks = append(c.chunks, chunk)
	if c.err != nil && len(c.chunks) >= c.after {
		return c.err
	}
	return nil
}

func (c *collector) content() string {
	var b strings.Builder
	for _, chunk := range c.chunks {
		b.WriteString(chunk.Content)
	}
	return b.String()
}

func TestValidateFilePath(t *testing.T) {
	testCases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "When the path names a file it should be accepted", path: "/var/log/messages"},
		{name: "When the path is nested it should be accepted", path: "/var/log/pods/app/0.log"},
		{name: "When the path is empty it should be refused", path: "", wantErr: true},
		{name: "When the path is relative it should be refused", path: "messages", wantErr: true},
		{name: "When the path ends with a separator it should be refused", path: "/var/log/", wantErr: true},
		{name: "When the path carries a parent segment it should be refused", path: "/var/log/../log/messages", wantErr: true},
		{name: "When the path escapes through parents it should be refused", path: "/var/log/../../etc/shadow", wantErr: true},
		{name: "When the path carries a NUL byte it should be refused", path: "/var/log/a\x00b", wantErr: true},
		{name: "When the path is at the length limit it should pass the length check", path: "/var/log/" + strings.Repeat("a", MaxFilePathLength-9)},
		{name: "When the path is over the length limit it should be refused", path: "/var/log/" + strings.Repeat("a", MaxFilePathLength), wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := validateFilePath(tc.path)
			if tc.wantErr {
				require.ErrorIs(err, errors.ErrLogSourceNotPermitted)
				return
			}
			require.NoError(err)
		})
	}
}

func TestContained(t *testing.T) {
	f := NewFile(log.NewPrefixLogger("test"))
	testCases := []struct {
		name    string
		path    string
		wantRel string
		wantErr bool
	}{
		{name: "When the file is in the root it should resolve", path: "/var/log/messages", wantRel: "messages"},
		{name: "When the file is nested it should resolve", path: "/var/log/pods/app/0.log", wantRel: "pods/app/0.log"},
		{name: "When the path has redundant separators it should still resolve", path: "//var//log//./messages", wantRel: "messages"},
		{name: "When the path is the root itself it should resolve to the directory", path: "/var/log", wantRel: "."},
		{name: "When a sibling directory shares a prefix it should be refused", path: "/var/logger/messages", wantErr: true},
		{name: "When a sibling name extends the root it should be refused", path: "/var/log.old", wantErr: true},
		{name: "When a numbered sibling is named it should be refused", path: "/var/log2/messages", wantErr: true},
		{name: "When a parent directory is named it should be refused", path: "/var", wantErr: true},
		{name: "When the filesystem root is named it should be refused", path: "/", wantErr: true},
		{name: "When an unrelated file is named it should be refused", path: "/etc/shadow", wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root, rel, err := f.contained(tc.path)
			if tc.wantErr {
				require.ErrorIs(err, errors.ErrLogSourceNotPermitted)
				return
			}
			require.NoError(err)
			require.Equal(PermittedFileRoot, root)
			require.Equal(tc.wantRel, rel)
		})
	}
}

func TestFileRetrieveSnapshot(t *testing.T) {
	testCases := []struct {
		name          string
		content       string
		req           FileRequest
		wantContent   string
		wantTruncated bool
	}{
		{name: "When the whole file is asked for it should be returned", content: "a\nb\nc\n", wantContent: "a\nb\nc\n"},
		{name: "When the file is empty nothing should be emitted", content: "", wantContent: ""},
		{
			name:        "When the last line is unterminated it should still be one line",
			content:     "a\nb",
			wantContent: "a\nb\n",
		},
		{name: "When a tail is asked for it should end at the last line", content: "a\nb\nc\n", req: FileRequest{TailLines: 2}, wantContent: "b\nc\n"},
		{
			name:        "When a tail and an offset are given the window should end earlier",
			content:     "a\nb\nc\nd\n",
			req:         FileRequest{TailLines: 2, LineOffset: 1},
			wantContent: "b\nc\n",
		},
		{name: "When a head offset is given it should skip from the start", content: "a\nb\nc\n", req: FileRequest{LineOffset: 2}, wantContent: "c\n"},
		{name: "When the offset passes the end it should be an empty success", content: "a\nb\n", req: FileRequest{LineOffset: 9}, wantContent: ""},
		{
			name:          "When the cap binds a head window it should keep the oldest lines",
			content:       "a\nb\nc\n",
			req:           FileRequest{MaxLines: 2},
			wantContent:   "a\nb\n",
			wantTruncated: true,
		},
		{
			name:          "When the cap binds a tail window it should keep the newest lines",
			content:       "a\nb\nc\nd\n",
			req:           FileRequest{TailLines: 3, MaxLines: 2},
			wantContent:   "c\nd\n",
			wantTruncated: true,
		},
		{
			name:        "When the cap exactly matches the result it should not be truncation",
			content:     "a\nb\n",
			req:         FileRequest{MaxLines: 2},
			wantContent: "a\nb\n",
		},
		{name: "When a line is blank it should be kept", content: "a\n\nb\n", wantContent: "a\n\nb\n"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f, root := newTestFile(t)
			path := filepath.Join(root, "messages")
			writeFile(t, path, tc.content)

			req := tc.req
			req.Path = path
			sink := &collector{}
			require.NoError(f.Retrieve(t.Context(), req, sink.sink))
			require.Equal(tc.wantContent, sink.content())

			var truncated bool
			for _, chunk := range sink.chunks {
				truncated = truncated || chunk.Truncated
			}
			require.Equal(tc.wantTruncated, truncated)
		})
	}
}

func TestFileRetrieveRefusals(t *testing.T) {
	f, root := newTestFile(t)

	t.Run("When the file does not exist it should be reported as absent", func(t *testing.T) {
		require := require.New(t)
		err := f.Retrieve(t.Context(), FileRequest{Path: filepath.Join(root, "absent")}, func(Chunk) error { return nil })
		require.ErrorIs(err, errors.ErrNotFound)
	})

	t.Run("When the path names a directory it should be refused as not a regular file", func(t *testing.T) {
		require := require.New(t)
		require.NoError(os.MkdirAll(filepath.Join(root, "dir"), 0o755))
		err := f.Retrieve(t.Context(), FileRequest{Path: filepath.Join(root, "dir")}, func(Chunk) error { return nil })
		require.ErrorIs(err, errors.ErrLogSourceNotRegularFile)
	})

	t.Run("When the path names a FIFO it should be refused as not a regular file", func(t *testing.T) {
		require := require.New(t)
		fifo := filepath.Join(root, "pipe")
		require.NoError(syscall.Mkfifo(fifo, 0o600))
		err := f.Retrieve(t.Context(), FileRequest{Path: fifo}, func(Chunk) error { return nil })
		require.ErrorIs(err, errors.ErrLogSourceNotRegularFile)
	})

	t.Run("When the source is not text it should be refused", func(t *testing.T) {
		require := require.New(t)
		path := filepath.Join(root, "binary")
		writeFile(t, path, "text\x00more")
		err := f.Retrieve(t.Context(), FileRequest{Path: path}, func(Chunk) error { return nil })
		require.ErrorIs(err, errors.ErrLogSourceNotTextEncoded)
	})

	t.Run("When the path is outside the permitted root it should be refused", func(t *testing.T) {
		require := require.New(t)
		outside := filepath.Join(t.TempDir(), "secret")
		writeFile(t, outside, "secret\n")
		err := f.Retrieve(t.Context(), FileRequest{Path: outside}, func(Chunk) error { return nil })
		require.ErrorIs(err, errors.ErrLogSourceNotPermitted)
	})

	t.Run("When no sink is given it should be refused", func(t *testing.T) {
		require := require.New(t)
		err := f.Retrieve(t.Context(), FileRequest{Path: filepath.Join(root, "messages")}, nil)
		require.ErrorIs(err, errors.ErrLogInvalidParameters)
	})

	t.Run("When the request is already cancelled it should open no source", func(t *testing.T) {
		require := require.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		path := filepath.Join(root, "messages")
		writeFile(t, path, "a\n")
		err := f.Retrieve(ctx, FileRequest{Path: path}, func(Chunk) error { return nil })
		require.ErrorIs(err, context.Canceled)
	})
}

func TestFileRetrieveSymlinks(t *testing.T) {
	f, root := newTestFile(t)
	outside := t.TempDir()

	writeFile(t, filepath.Join(root, "real.log"), "inside\n")
	writeFile(t, filepath.Join(outside, "secret"), "outside\n")

	require.NoError(t, os.Symlink("real.log", filepath.Join(root, "inside-link")))
	require.NoError(t, os.Symlink("../"+filepath.Base(outside)+"/secret", filepath.Join(root, "escaping-link")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "absolute-link")))
	require.NoError(t, os.Symlink("loop", filepath.Join(root, "loop")))

	testCases := []struct {
		name    string
		link    string
		wantErr error
		want    string
	}{
		{name: "When a relative link stays inside the root it should be followed", link: "inside-link", want: "inside\n"},
		{name: "When a relative link leaves the root it should be refused", link: "escaping-link", wantErr: errors.ErrLogSourceNotPermitted},
		{name: "When a link is absolute it should be refused", link: "absolute-link", wantErr: errors.ErrLogSourceNotPermitted},
		{name: "When a link loops it should be reported as unreadable", link: "loop", wantErr: errors.ErrLogSourceNotReadable},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			sink := &collector{}
			err := f.Retrieve(t.Context(), FileRequest{Path: filepath.Join(root, tc.link)}, sink.sink)
			if tc.wantErr != nil {
				require.ErrorIs(err, tc.wantErr)
				return
			}
			require.NoError(err)
			require.Equal(tc.want, sink.content())
		})
	}
}

func TestFileRetrieveIsAPointInTimePage(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t)
	path := filepath.Join(root, "messages")
	writeFile(t, path, "a\nb\n")

	sink := &collector{}
	grow := func(chunk Chunk) error {
		require.NoError(os.WriteFile(path, []byte("a\nb\nc\nd\n"), 0o600))
		return sink.sink(chunk)
	}
	require.NoError(f.Retrieve(t.Context(), FileRequest{Path: path}, grow))
	require.Equal("a\nb\n", sink.content(),
		"when the file grows during a snapshot the page should hold the region admitted")
}

func TestFileScanStopsAtTheRegionFixedAtAdmission(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t)
	path := filepath.Join(root, "messages")
	// Enough lines that the classification sample cannot hold the file, so
	// the scan has to read blocks of its own and the admitted end is what
	// stops it rather than the source simply running out.
	var original strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&original, "line-%03d\n", i)
	}
	writeFile(t, path, original.String())

	// The seam the production path itself uses: admission fixes the region,
	// and the scan that follows reads within it.
	src, head, err := f.admit(path, false)
	require.NoError(err)
	t.Cleanup(src.close)
	admitted := src.info.Size()
	require.Equal(int64(original.Len()), admitted, "admission fixes the region at the size then on disk")

	// Append after admission and before the scan reads, so the new bytes lie
	// beyond the admitted end and were never part of the sample.
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(err)
	_, writeErr := fh.WriteString("appended-after-admission\n")
	require.NoError(writeErr)
	require.NoError(fh.Close())
	grown, err := os.Stat(path)
	require.NoError(err)
	require.Greater(grown.Size(), admitted, "the fixture must have grown before the scan ran")

	lines, truncated, err := f.scan(t.Context(), t.Context(), src, head, FileRequest{Path: path})
	require.NoError(err)

	require.False(truncated)
	require.Len(lines, 200, "the page holds the admitted region and nothing appended after it")
	require.Equal("line-000", lines[0])
	require.Equal("line-199", lines[len(lines)-1])
	require.NotContains(strings.Join(lines, "\n"), "appended-after-admission")
	require.Equal(admitted, src.off,
		"the read stopped on the admitted end, not on the file's current size")
}

func TestFileRetrieveHoldsTheAdmittedRegionWhileItIsStillEmitting(t *testing.T) {
	require := require.New(t)
	// One line per chunk, so the file grows between emissions rather than
	// only after the last one: every later chunk still has to come from the
	// region admitted at the start.
	f, root := newTestFile(t, WithChunkBytes(minChunkBytes))
	path := filepath.Join(root, "messages")
	line := strings.Repeat("x", minChunkBytes) + "\n"
	writeFile(t, path, line+line+line)

	sink := &collector{}
	grown := 0
	grow := func(chunk Chunk) error {
		grown++
		require.NoError(os.WriteFile(path, []byte(line+line+line+strings.Repeat("late\n", grown)), 0o600))
		return sink.sink(chunk)
	}

	require.NoError(f.Retrieve(t.Context(), FileRequest{Path: path}, grow))

	require.Greater(len(sink.chunks), 1, "the fixture needs more than one chunk to be meaningful")
	require.Greater(grown, 1, "the file must have grown before the last chunk was emitted")
	require.Equal(line+line+line, sink.content(),
		"a page admitted before the growth must not carry anything appended after it")
	require.False(sink.chunks[len(sink.chunks)-1].Truncated,
		"a page that held the whole admitted region is not truncated")
}

func TestFileRetrieveLeavesContentAfterAHeadPageUnassembled(t *testing.T) {
	require := require.New(t)
	// The line after the page is longer than the buffer a logical line is
	// allowed to occupy. The page is already complete when it appears, so
	// only its existence is needed and it is never assembled or charged.
	f, root := newTestFile(t, WithFileMaxBufferBytes(64))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "a\nb\nc\n"+strings.Repeat("x", 200))

	sink := &collector{}
	require.NoError(f.Retrieve(t.Context(), FileRequest{Path: path, MaxLines: 3}, sink.sink))

	require.Equal("a\nb\nc\n", sink.content())
	require.True(sink.chunks[len(sink.chunks)-1].Truncated,
		"the content beyond the page is reported even though it was never read into a line")
}

func TestFileRetrievePageBoundaries(t *testing.T) {
	testCases := []struct {
		name          string
		content       string
		req           FileRequest
		wantContent   string
		wantTruncated bool
	}{
		{
			name:        "When a head page exactly fits the file it should not be truncated",
			content:     "a\nb\nc\n",
			req:         FileRequest{MaxLines: 3},
			wantContent: "a\nb\nc\n",
		},
		{
			name:          "When one line is left over a head page should report it without returning it",
			content:       "a\nb\nc\nd\n",
			req:           FileRequest{MaxLines: 3},
			wantContent:   "a\nb\nc\n",
			wantTruncated: true,
		},
		{
			name:        "When a head page with an offset exactly fits it should not be truncated",
			content:     "a\nb\nc\nd\n",
			req:         FileRequest{MaxLines: 2, LineOffset: 2},
			wantContent: "c\nd\n",
		},
		{
			name:          "When a line follows a head page with an offset it should be reported",
			content:       "a\nb\nc\nd\ne\n",
			req:           FileRequest{MaxLines: 2, LineOffset: 2},
			wantContent:   "c\nd\n",
			wantTruncated: true,
		},
		{
			name:        "When the last line of a head page is unterminated it should still close the page",
			content:     "a\nb\nc",
			req:         FileRequest{MaxLines: 3},
			wantContent: "a\nb\nc\n",
		},
		{
			name:          "When an unterminated line follows a head page it should be reported",
			content:       "a\nb\nc\nd",
			req:           FileRequest{MaxLines: 3},
			wantContent:   "a\nb\nc\n",
			wantTruncated: true,
		},
		{
			name:        "When a tail exactly fits the file it should return every line",
			content:     "a\nb\nc\n",
			req:         FileRequest{TailLines: 3},
			wantContent: "a\nb\nc\n",
		},
		{
			name:        "When lines precede a tail they should be left out without truncating",
			content:     "a\nb\nc\nd\n",
			req:         FileRequest{TailLines: 3},
			wantContent: "b\nc\nd\n",
		},
		{
			name:        "When a tail and an offset exactly fit they should return the oldest lines",
			content:     "a\nb\nc\n",
			req:         FileRequest{TailLines: 2, LineOffset: 1},
			wantContent: "a\nb\n",
		},
		{
			name:        "When a tail and an offset fall inside the file the window should be interior",
			content:     "a\nb\nc\nd\ne\nf\n",
			req:         FileRequest{TailLines: 2, LineOffset: 2},
			wantContent: "c\nd\n",
		},
		{
			name:        "When an offset moves a tail to the start it should stop at the first line",
			content:     "a\nb\nc\nd\n",
			req:         FileRequest{TailLines: 2, LineOffset: 2},
			wantContent: "a\nb\n",
		},
		{
			name:        "When the cap binds a tail that exactly fits it should not be truncated",
			content:     "a\nb\n",
			req:         FileRequest{TailLines: 5, MaxLines: 2},
			wantContent: "a\nb\n",
		},
		{
			name:          "When the cap binds a tail and a line is displaced it should be truncated",
			content:       "a\nb\nc\n",
			req:           FileRequest{TailLines: 5, MaxLines: 2},
			wantContent:   "b\nc\n",
			wantTruncated: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f, root := newTestFile(t)
			path := filepath.Join(root, "messages")
			writeFile(t, path, tc.content)

			sink := &collector{}
			req := tc.req
			req.Path = path
			require.NoError(f.Retrieve(t.Context(), req, sink.sink))

			require.Equal(tc.wantContent, sink.content())
			require.NotEmpty(sink.chunks, "a retrieval always closes with a chunk")
			require.Equal(tc.wantTruncated, sink.chunks[len(sink.chunks)-1].Truncated)
		})
	}
}

func TestFileRetrieveRefusesAnOversizedResponse(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithMaxContentBytes(8))
	path := filepath.Join(root, "messages")
	writeFile(t, path, strings.Repeat("line\n", 10))

	sink := &collector{}
	err := f.Retrieve(t.Context(), FileRequest{Path: path}, sink.sink)
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
	require.Empty(sink.chunks, "when the response is too large nothing should be emitted first")
}

func TestFileRetrieveReturnsTheSinkErrorUnchanged(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t)
	path := filepath.Join(root, "messages")
	writeFile(t, path, "a\nb\n")

	want := fmt.Errorf("the caller went away")
	err := f.Retrieve(t.Context(), FileRequest{Path: path}, func(Chunk) error { return want })
	require.ErrorIs(err, want, "when the sink fails it should not be reported as a source fault")
}

func TestFileRetrieveSplitsLongLinesOnRuneBoundaries(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithChunkBytes(8))
	path := filepath.Join(root, "messages")
	writeFile(t, path, strings.Repeat("é", 10)+"\n")

	sink := &collector{}
	require.NoError(f.Retrieve(t.Context(), FileRequest{Path: path}, sink.sink))
	require.Greater(len(sink.chunks), 1, "when a line exceeds a chunk it should be split")
	require.Equal(strings.Repeat("é", 10)+"\n", sink.content())
	for _, chunk := range sink.chunks {
		require.True(strings.ToValidUTF8(chunk.Content, "�") == chunk.Content,
			"when a chunk is cut it should not split a rune")
	}
}

func TestFileRetrieveUTF16Source(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t)
	path := filepath.Join(root, "messages")
	require.NoError(os.WriteFile(path, utf16Bytes("héllo\nwörld\n", false, true), 0o600))

	sink := &collector{}
	require.NoError(f.Retrieve(t.Context(), FileRequest{Path: path}, sink.sink))
	require.Equal("héllo\nwörld\n", sink.content())
}

func TestFileRetrieveRefusesAnUnterminatedOversizedLine(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithFileMaxBufferBytes(16))
	path := filepath.Join(root, "messages")
	writeFile(t, path, strings.Repeat("x", 100))

	err := f.Retrieve(t.Context(), FileRequest{Path: path}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
}

func TestFileRetrieveRefusesTooManyRetainedLines(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithFileMaxLines(3))
	path := filepath.Join(root, "messages")
	writeFile(t, path, strings.Repeat("x\n", 10))

	err := f.Retrieve(t.Context(), FileRequest{Path: path}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
}

func TestFileRequestValidate(t *testing.T) {
	testCases := []struct {
		name    string
		req     FileRequest
		wantErr bool
	}{
		{name: "When the request is well formed it should be accepted", req: FileRequest{Path: "/var/log/messages", TailLines: 10}},
		{name: "When the path is relative it should be refused", req: FileRequest{Path: "messages"}, wantErr: true},
		{name: "When the path carries a parent segment it should be refused", req: FileRequest{Path: "/var/log/../etc/shadow"}, wantErr: true},
		{name: "When the tail is negative it should be refused", req: FileRequest{Path: "/var/log/a", TailLines: -1}, wantErr: true},
		{name: "When the offset is negative it should be refused", req: FileRequest{Path: "/var/log/a", LineOffset: -1}, wantErr: true},
		{name: "When the cap is negative it should be refused", req: FileRequest{Path: "/var/log/a", MaxLines: -1}, wantErr: true},
		{name: "When an offset is combined with follow it should be refused", req: FileRequest{Path: "/var/log/a", Follow: true, LineOffset: 1}, wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := tc.req.Validate()
			if tc.wantErr {
				require.Error(err)
				return
			}
			require.NoError(err)
		})
	}
}

func TestFileOptionGuards(t *testing.T) {
	require := require.New(t)
	f := NewFile(log.NewPrefixLogger("test"),
		WithChunkBytes(1),
		WithMaxContentBytes(0),
		WithFileMaxBufferBytes(-1),
		WithFileMaxLines(0),
		WithFileScanBudget(2*DefaultScanBudget),
		WithPollInterval(0),
		WithDrainQuantum(-1),
		WithReplaceGrace(0),
	)
	require.Equal(DefaultChunkBytes, f.chunkBytes)
	require.Equal(DefaultMaxContentBytes, f.maxContentBytes)
	require.Equal(int64(DefaultMaxBufferBytes), f.maxBufferBytes)
	require.Equal(DefaultMaxLines, f.maxLines)
	require.Equal(DefaultScanBudget, f.scanBudget)
	require.Equal(DefaultPollInterval, f.pollInterval)
	require.Equal(DefaultDrainQuantum, f.drainQuantum)
	require.Equal(DefaultReplaceGrace, f.replaceGrace)

	tuned := NewFile(log.NewPrefixLogger("test"), WithPollInterval(time.Millisecond), WithFileScanBudget(time.Second))
	require.Equal(time.Millisecond, tuned.pollInterval)
	require.Equal(time.Second, tuned.scanBudget)
}

func TestChunkWriterFlagsRideWithContent(t *testing.T) {
	require := require.New(t)
	sink := &collector{}
	w := newChunkWriter(sink.sink, 1024, 0)

	w.pendRotated()
	require.NoError(w.marker(Chunk{BacklogComplete: true}))
	require.Len(sink.chunks, 1)
	require.True(sink.chunks[0].BacklogComplete)
	require.False(sink.chunks[0].Rotated, "when a marker carries no content it should not claim a rotation")

	require.NoError(w.write("content\n"))
	require.NoError(w.flush(false))
	require.Len(sink.chunks, 2)
	require.True(sink.chunks[1].Rotated, "when content from the replacement arrives it should be marked")

	require.NoError(w.flush(false))
	require.Len(sink.chunks, 2, "when nothing is buffered an empty flush should emit nothing")

	require.NoError(w.flush(true))
	require.Len(sink.chunks, 3, "when the cap bit the final flag should still be delivered")
	require.True(sink.chunks[2].Truncated)
}
