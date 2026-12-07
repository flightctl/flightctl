package logs

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// withRoots points a File at a disposable fixture tree.
//
// It lives in the test file on purpose. The permitted roots are compiled into
// the package and there is no production option that sets them, so no caller
// can widen the permitted set; the tests reach the field because they are the
// same package, and nothing outside it can.
func withRoots(roots ...string) FileOption {
	return func(f *File) { f.roots = roots }
}

func newTestFile(t *testing.T, root string, opts ...FileOption) *File {
	t.Helper()
	return NewFile(nil, append([]FileOption{withRoots(root)}, opts...)...)
}

// collect runs one retrieval and returns every chunk it emitted. Chunks are
// kept whole rather than joined, so a test can assert where the boundaries
// fell as well as what the content was.
func collect(f *File, req FileRequest) ([]Chunk, error) {
	return collectCtx(context.Background(), f, req)
}

func collectCtx(ctx context.Context, f *File, req FileRequest) ([]Chunk, error) {
	var chunks []Chunk
	err := f.Retrieve(ctx, req, func(c Chunk) error {
		chunks = append(chunks, c)
		return nil
	})
	return chunks, err
}

func content(chunks []Chunk) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(c.Content)
	}
	return b.String()
}

// writeFixture creates a file under root and returns its absolute path.
func writeFixture(t *testing.T, root, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func utf16Bytes(t *testing.T, s string, bigEndian bool) []byte {
	t.Helper()
	out := []byte{0xFF, 0xFE}
	if bigEndian {
		out = []byte{0xFE, 0xFF}
	}
	for _, r := range s {
		units := []uint16{uint16(r)}
		if r > 0xFFFF {
			v := uint32(r) - 0x10000
			units = []uint16{uint16(0xD800 + (v >> 10)), uint16(0xDC00 + (v & 0x3FF))}
		}
		for _, u := range units {
			if bigEndian {
				out = append(out, byte(u>>8), byte(u))
			} else {
				out = append(out, byte(u), byte(u>>8))
			}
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

func TestValidateFilePath(t *testing.T) {
	testCases := []struct {
		name string
		path string
		err  error
	}{
		{
			name: "When the path is empty it should be refused as not permitted",
			path: "",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is relative it should be refused as not permitted",
			path: "var/log/messages",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path ends with a separator it should be refused as not permitted",
			path: "/var/log/dir/",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path carries a parent segment it should be refused even though cleaning resolves it inside the root",
			path: "/var/log/../log/messages",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path escapes through a parent segment it should be refused as not permitted",
			path: "/var/log/../../etc/shadow",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path contains a NUL byte it should be refused as not permitted",
			path: "/var/log/mess\x00ages",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is longer than the maximum it should be refused as not permitted",
			path: "/var/log/" + strings.Repeat("a", MaxFilePathLength),
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is absolute and well formed it should be accepted",
			path: "/var/log/messages",
		},
		{
			name: "When the path is exactly at the maximum length it should be accepted",
			path: "/var/log/" + strings.Repeat("a", MaxFilePathLength-len("/var/log/")),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := validateFilePath(tc.path)
			if tc.err == nil {
				require.NoError(err)
				return
			}
			require.ErrorIs(err, tc.err)
		})
	}
}

func TestFileContained(t *testing.T) {
	f := NewFile(nil)

	testCases := []struct {
		name string
		path string
		rel  string
		err  error
	}{
		{
			name: "When the path is inside the permitted root it should resolve to the remainder",
			path: "/var/log/messages",
			rel:  "messages",
		},
		{
			name: "When the path is nested inside the permitted root it should keep its subdirectories",
			path: "/var/log/pods/app/0.log",
			rel:  "pods/app/0.log",
		},
		{
			name: "When the path needs cleaning it should resolve to the cleaned remainder",
			path: "//var//log//./messages",
			rel:  "messages",
		},
		{
			name: "When the path is the permitted root itself it should resolve to the root directory",
			path: "/var/log",
			rel:  ".",
		},
		{
			name: "When the path only looks like the permitted root it should be refused as not permitted",
			path: "/var/logger/messages",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path shares the root's prefix without a separator it should be refused as not permitted",
			path: "/var/log.old",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path extends the root's last component it should be refused as not permitted",
			path: "/var/log2/messages",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is a prefix of the root rather than inside it it should be refused as not permitted",
			path: "/var/lo",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is the root's parent it should be refused as not permitted",
			path: "/var",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is the filesystem root it should be refused as not permitted",
			path: "/",
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the path is outside the permitted root it should be refused as not permitted",
			path: "/etc/shadow",
			err:  errors.ErrLogSourceNotPermitted,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root, rel, err := f.contained(tc.path)
			if tc.err != nil {
				require.ErrorIs(err, tc.err)
				return
			}
			require.NoError(err)
			require.Equal(PermittedFileRoot, root)
			require.Equal(tc.rel, rel)
		})
	}
}

// TestPermittedFileRootsIsOneCompiledRoot pins the allowlist itself.
//
// Every other case here asks what happens to one path. None of them would
// notice a second tree appearing in the table, because a widened allowlist
// refuses nothing it refused before -- it only starts permitting something
// new. Pinning the table makes widening it a deliberate edit to this
// expectation rather than a silent one.
func TestPermittedFileRootsIsOneCompiledRoot(t *testing.T) {
	require := require.New(t)

	require.Equal([]string{PermittedFileRoot}, permittedFileRoots,
		"the permitted set is one compiled root")
	require.Equal(permittedFileRoots, NewFile(nil).roots,
		"a file source with no options reads from exactly the compiled set")
}

func TestFileAdmission(t *testing.T) {
	root := t.TempDir()
	f := newTestFile(t, root)

	writeFixture(t, root, "messages", []byte("alpha\nbeta\n"))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(root), "outside.log"), []byte("secret\n"), 0o600))
	require.NoError(t, os.Symlink("messages", filepath.Join(root, "inside.link")))
	require.NoError(t, os.Symlink("../outside.log", filepath.Join(root, "escape.link")))
	require.NoError(t, os.Symlink("/etc/hostname", filepath.Join(root, "absolute.link")))
	require.NoError(t, os.Symlink("loop.link", filepath.Join(root, "loop.link")))

	testCases := []struct {
		name     string
		path     string
		expected string
		err      error
	}{
		{
			name:     "When the file is a regular file inside the root it should be read",
			path:     filepath.Join(root, "messages"),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When a relative symlink stays inside the root it should be followed",
			path:     filepath.Join(root, "inside.link"),
			expected: "alpha\nbeta\n",
		},
		{
			name: "When a relative symlink leaves the root it should be refused as not permitted",
			path: filepath.Join(root, "escape.link"),
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When a symlink is absolute it should be refused as not permitted",
			path: filepath.Join(root, "absolute.link"),
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When a symlink loops it should be refused as not readable",
			path: filepath.Join(root, "loop.link"),
			err:  errors.ErrLogSourceNotReadable,
		},
		{
			name: "When the path names a directory it should be refused as not a regular file",
			path: filepath.Join(root, "dir"),
			err:  errors.ErrLogSourceNotRegularFile,
		},
		{
			name: "When the path names the root itself it should be refused as not a regular file",
			path: root,
			err:  errors.ErrLogSourceNotRegularFile,
		},
		{
			name: "When the file does not exist it should be refused as not found",
			path: filepath.Join(root, "absent"),
			err:  errors.ErrNotFound,
		},
		{
			name: "When a parent component does not exist it should be refused as not found",
			path: filepath.Join(root, "absent", "child"),
			err:  errors.ErrNotFound,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			chunks, err := collect(f, FileRequest{Path: tc.path})
			if tc.err != nil {
				require.ErrorIs(err, tc.err)
				require.Empty(chunks, "a refused retrieval must emit nothing")
				return
			}
			require.NoError(err)
			require.Equal(tc.expected, content(chunks))
		})
	}
}

// TestFileAdmissionOpensFifoWithoutBlocking proves the non-blocking open
// reaches the kernel. A FIFO with no writer blocks a plain read-only open
// indefinitely, so an admission that returns at all shows O_NONBLOCK survived
// os.Root's contained path resolution.
func TestFileAdmissionOpensFifoWithoutBlocking(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	f := newTestFile(t, root)

	fifo := filepath.Join(root, "pipe")
	require.NoError(syscall.Mkfifo(fifo, 0o644))

	done := make(chan error, 1)
	go func() {
		_, err := collect(f, FileRequest{Path: fifo})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(err, errors.ErrLogSourceNotRegularFile)
	case <-time.After(10 * time.Second):
		require.Fail("opening a FIFO blocked, so O_NONBLOCK did not reach the open")
	}
}

// TestFileAdmissionRejectsDeviceNode needs a device node, which an unprivileged
// process may not create. Where mknod is refused the case is skipped rather
// than faked: a symlink to a real device would leave the permitted root and be
// rejected for the wrong reason, which would prove nothing about the
// regular-file check.
func TestFileAdmissionRejectsDeviceNode(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	node := filepath.Join(root, "null")
	if err := unix.Mknod(node, unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))); err != nil {
		t.Skipf("cannot create a device node as this user: %v", err)
	}
	_, err := collect(newTestFile(t, root), FileRequest{Path: node})
	require.ErrorIs(err, errors.ErrLogSourceNotRegularFile)
}

func TestFileAdmissionUnreadableFile(t *testing.T) {
	require := require.New(t)
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the permission bits this case depends on")
	}
	root := t.TempDir()
	p := writeFixture(t, root, "secret.log", []byte("alpha\n"))
	require.NoError(os.Chmod(p, 0o000))

	_, err := collect(newTestFile(t, root), FileRequest{Path: p})
	require.ErrorIs(err, errors.ErrLogSourceNotReadable)
}

// TestFileEligibleContent covers the shapes of eligible log data that the
// admission cases above do not: a structured payload, a file with nothing in
// it read through a window, and the same bytes behind two different modes.
func TestFileEligibleContent(t *testing.T) {
	// Structured lines are ordinary content: the braces, quotes and colons a
	// serialized record is made of are text like any other, and the source
	// returns the bytes rather than anything derived from them.
	structured := `{"level":"info","msg":"first","seq":1}` + "\n" +
		`{"level":"warn","msg":"second","seq":2}` + "\n"

	t.Run("When a structured log file is read it should be returned byte for byte", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "structured.log", []byte(structured))

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(structured, content(chunks))
	})

	t.Run("When a structured log file is windowed it should keep whole records", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "structured.log", []byte(structured))

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p, TailLines: 1})
		require.NoError(err)
		require.Equal(`{"level":"warn","msg":"second","seq":2}`+"\n", content(chunks))
	})

	// An empty source is text, so every window over it is an ordinary empty
	// success rather than a refusal, and nothing was cut short.
	for _, tc := range []struct {
		name    string
		request FileRequest
	}{
		{name: "no window", request: FileRequest{}},
		{name: "a tail window", request: FileRequest{TailLines: 5}},
		{name: "a head offset", request: FileRequest{LineOffset: 3}},
		{name: "a tail window past an offset", request: FileRequest{TailLines: 5, LineOffset: 3}},
		{name: "a line cap", request: FileRequest{MaxLines: 2}},
	} {
		t.Run("When an empty file is read through "+tc.name+" it should succeed carrying nothing", func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			request := tc.request
			request.Path = writeFixture(t, root, "empty.log", nil)

			chunks, err := collect(newTestFile(t, root), request)
			require.NoError(err)
			require.Empty(content(chunks))
			for _, chunk := range chunks {
				require.False(chunk.Truncated, "nothing was dropped, so nothing is truncated")
			}
		})
	}

	// Which user owns a fixture is the test runner's, not something the
	// source decides; what it does decide is that a mode it can open is read
	// the same way whichever mode that is.
	for _, mode := range []os.FileMode{0o600, 0o640, 0o644} {
		t.Run(fmt.Sprintf("When a readable file carries mode %#o it should be read like any other", mode), func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			p := filepath.Join(root, "modal.log")
			require.NoError(os.WriteFile(p, []byte("alpha\nbeta\n"), mode))

			chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
			require.NoError(err)
			require.Equal("alpha\nbeta\n", content(chunks))
		})
	}
}

// TestFileIneligibleKindsAreDistinguished checks that the kinds a retrieval
// refuses are told apart from one another.
//
// Each kind already has a case of its own, but a source that collapsed them
// onto one reason would still pass every one of those: they assert what a
// path is refused for, never that two paths are refused differently. A caller
// branches on the reason, so the distinctions are the contract.
func TestFileIneligibleKindsAreDistinguished(t *testing.T) {
	root := t.TempDir()
	f := newTestFile(t, root)

	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644))

	socket := filepath.Join(root, "sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err, "a unix socket is needed to stand for a non-regular file that is not a pipe")
	t.Cleanup(func() { _ = listener.Close() })

	// A NUL byte with no byte-order mark is what makes a file unreadable as
	// text. It is ordinary binary data, not a payload: the point is only that
	// the decoder refuses it.
	writeFixture(t, root, "binary.log", []byte("alpha\x00beta\n"))

	testCases := []struct {
		name string
		path string
		err  error
	}{
		{
			name: "a directory",
			path: filepath.Join(root, "dir"),
			err:  errors.ErrLogSourceNotRegularFile,
		},
		{
			name: "a named pipe",
			path: filepath.Join(root, "pipe"),
			err:  errors.ErrLogSourceNotRegularFile,
		},
		{
			// Not the shape refusal the directory and the pipe get: the
			// kernel refuses to open a socket by name at all, so this one is
			// decided by the open rather than by the stat that follows it.
			name: "a socket",
			path: socket,
			err:  errors.ErrLogSourceNotReadable,
		},
		{
			name: "a regular file that is not text",
			path: filepath.Join(root, "binary.log"),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "a name nothing occupies",
			path: filepath.Join(root, "absent.log"),
			err:  errors.ErrNotFound,
		},
	}

	refusals := make(map[string]error, len(testCases))
	for _, tc := range testCases {
		t.Run("When the path names "+tc.name+" it should be refused for that reason alone", func(t *testing.T) {
			require := require.New(t)
			chunks, err := collect(f, FileRequest{Path: tc.path})
			require.ErrorIs(err, tc.err)
			require.Empty(chunks, "a refused retrieval must emit nothing")
			refusals[tc.name] = err
		})
	}

	t.Run("When the refusals are compared they should not collapse onto one reason", func(t *testing.T) {
		require := require.New(t)
		require.Len(refusals, len(testCases), "every kind above must have been exercised")

		// Shape, readability, encoding and absence are four different
		// answers. A reader that retried on absence, gave up on shape and
		// reported encoding to an operator needs them apart.
		others := []error{
			errors.ErrLogSourceNotRegularFile,
			errors.ErrLogSourceNotReadable,
			errors.ErrLogSourceNotTextEncoded,
			errors.ErrNotFound,
		}
		for name, own := range map[string]error{
			"a directory":                     errors.ErrLogSourceNotRegularFile,
			"a socket":                        errors.ErrLogSourceNotReadable,
			"a regular file that is not text": errors.ErrLogSourceNotTextEncoded,
			"a name nothing occupies":         errors.ErrNotFound,
		} {
			got := refusals[name]
			require.ErrorIs(got, own, "%s keeps its own reason", name)
			for _, other := range others {
				if other == own {
					continue
				}
				require.NotErrorIs(got, other, "%s must not also read as another kind's reason", name)
			}
		}

		// The pipe and the directory share the shape reason deliberately:
		// both are refused for not being a regular file, and nothing about
		// which non-regular shape they are reaches the caller.
		require.ErrorIs(refusals["a named pipe"], errors.ErrLogSourceNotRegularFile)
	})
}

func TestFileTextClassification(t *testing.T) {
	// A sample long enough to make the control-character ratio meaningful.
	clean := strings.Repeat("abcdefghij", 10)

	testCases := []struct {
		name     string
		data     []byte
		expected string
		err      error
	}{
		{
			name:     "When the file is empty it should be read as text with no content",
			data:     nil,
			expected: "",
		},
		{
			name:     "When the file is plain UTF-8 it should be read as is",
			data:     []byte("alpha\nbeta\n"),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When the file carries a UTF-8 byte-order mark it should be stripped from the output",
			data:     append([]byte{0xEF, 0xBB, 0xBF}, []byte("alpha\n")...),
			expected: "alpha\n",
		},
		{
			name:     "When the file carries a UTF-16LE mark it should be transcoded without the mark",
			data:     utf16Bytes(t, "alpha\nbeta\n", false),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When the file carries a UTF-16BE mark it should be transcoded without the mark",
			data:     utf16Bytes(t, "alpha\nbeta\n", true),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When a UTF-16 file uses a surrogate pair it should be transcoded to one rune",
			data:     utf16Bytes(t, "a\U0001F600b\n", false),
			expected: "a\U0001F600b\n",
		},
		{
			name:     "When the file carries a UTF-32LE mark it should be transcoded without the mark",
			data:     utf32Bytes("alpha\nbeta\n", false),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When the file carries a UTF-32BE mark it should be transcoded without the mark",
			data:     utf32Bytes("alpha\nbeta\n", true),
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When the file encodes a replacement character it should be content and not a decoding fault",
			data:     []byte("alpha � beta\n"),
			expected: "alpha � beta\n",
		},
		{
			name: "When the file holds a NUL byte and no mark explains it it should be refused as not text",
			data: []byte("alpha\x00beta\n"),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When the file holds malformed UTF-8 it should be refused as not text",
			data: []byte("alpha\xC3\x28beta\n"),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When the file holds an overlong UTF-8 sequence it should be refused as not text",
			data: []byte("alpha\xC0\xAFbeta\n"),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When a UTF-16 file holds an unpaired surrogate it should be refused as not text",
			data: append(utf16Bytes(t, "alpha", false), 0x00, 0xD8, 0x0A, 0x00),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When a UTF-32 file holds a value above the Unicode maximum it should be refused as not text",
			data: append(utf32Bytes("alpha", false), 0x00, 0x00, 0x11, 0x00),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When a UTF-32 file holds a surrogate code point it should be refused as not text",
			data: append(utf32Bytes("alpha", false), 0x00, 0xD8, 0x00, 0x00),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When the file ends with a truncated UTF-8 sequence it should be refused as not text",
			data: []byte("alpha\xE2\x82"),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When the file ends with an odd UTF-16 byte it should be refused as not text",
			data: append(utf16Bytes(t, "alpha", false), 0x41),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When one character in ten is a non-exempt control character it should be refused as not text",
			data: []byte(strings.Repeat("abcdefghi\x01", 10)),
			err:  errors.ErrLogSourceNotTextEncoded,
		},
		{
			name:     "When the exempt whitespace and escape characters are dense it should still be read as text",
			data:     []byte(strings.Repeat("ab\t\n\r\f\v\x1b", 10)),
			expected: strings.Repeat("ab\t\n\r\f\v\x1b", 10) + "\n",
		},
		{
			name:     "When control characters stay below one in ten it should be read as text",
			data:     []byte(clean + "\x01\n"),
			expected: clean + "\x01\n",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			p := writeFixture(t, root, "sample.log", tc.data)
			chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
			if tc.err != nil {
				require.ErrorIs(err, tc.err)
				require.Empty(chunks, "a source refused at admission must emit nothing")
				return
			}
			require.NoError(err)
			require.Equal(tc.expected, content(chunks))
		})
	}
}

// TestFileClassificationSampleBoundary covers the two boundaries the first
// read creates: a multi-byte sequence split across the end of the sample, and
// content that only stops being text after the sample has been accepted.
func TestFileClassificationSampleBoundary(t *testing.T) {
	t.Run("When a rune straddles the end of the classification sample it should be decoded whole", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// Land the three-byte rune so that exactly one of its bytes is inside
		// the sample.
		head := strings.Repeat("a", ClassifySampleBytes-1)
		body := head + "€" + "\n"
		p := writeFixture(t, root, "edge.log", []byte(body))

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(body, content(chunks))
	})

	t.Run("When a UTF-16 code unit straddles the end of the classification sample it should be decoded whole", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// The mark is two bytes, so an odd number of following code units puts
		// a unit boundary across the sample edge.
		text := strings.Repeat("a", ClassifySampleBytes/2) + "€\n"
		p := writeFixture(t, root, "edge16.log", utf16Bytes(t, text, false))

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(text, content(chunks))
	})

	t.Run("When the content stops being valid after the sample it should fail without emitting the prefix", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		data := append([]byte(strings.Repeat("a", ClassifySampleBytes)+"\n"), 0xC3, 0x28, '\n')
		p := writeFixture(t, root, "late.log", data)

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
		require.ErrorIs(err, errors.ErrLogSourceNotTextEncoded)
		require.Empty(chunks, "a finite read assembles its page before emitting, so a late fault is still pre-content")
	})

	t.Run("When a NUL byte appears only after the sample it should be read as content", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// The binary signal is an admission check on the sample. Past it, a
		// NUL is a valid code point and the control-character ratio is what
		// decides, which a single NUL in a large file does not reach.
		data := []byte(strings.Repeat("a", ClassifySampleBytes) + "\n" + "b\x00c\n")
		p := writeFixture(t, root, "latenul.log", data)

		chunks, err := collect(newTestFile(t, root), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(string(data), content(chunks))
	})
}

func TestFileWindow(t *testing.T) {
	// Ten numbered lines, one blank, and an unterminated final line.
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&b, "line%02d\n", i)
	}
	b.WriteString("\n")
	b.WriteString("tail")
	body := b.String()
	// Every line is emitted with a terminator, including a final line the
	// source left unterminated: the two are one logical line either way, which
	// is the same rendering the journal source produces.
	rendered := body + "\n"

	testCases := []struct {
		name      string
		req       FileRequest
		expected  string
		truncated bool
	}{
		{
			name:     "When no window is given it should return every line",
			req:      FileRequest{},
			expected: rendered,
		},
		{
			name:     "When tailLines is given it should return that many lines from the end",
			req:      FileRequest{TailLines: 3},
			expected: "line10\n\ntail\n",
		},
		{
			name:     "When tailLines and lineOffset are given the window should end at the offset",
			req:      FileRequest{TailLines: 2, LineOffset: 2},
			expected: "line09\nline10\n",
		},
		{
			name:     "When lineOffset is given without tailLines it should skip from the head",
			req:      FileRequest{LineOffset: 9},
			expected: "line10\n\ntail\n",
		},
		{
			name:     "When lineOffset reaches past the end it should be an empty success",
			req:      FileRequest{LineOffset: 100},
			expected: "",
		},
		{
			name:     "When tailLines reaches past the start it should return every line",
			req:      FileRequest{TailLines: 100},
			expected: rendered,
		},
		{
			name:     "When tailLines and lineOffset together reach past the start it should return what remains",
			req:      FileRequest{TailLines: 100, LineOffset: 10},
			expected: "line01\nline02\n",
		},
		{
			name:      "When the cap narrows a tail window it should report truncation",
			req:       FileRequest{TailLines: 5, MaxLines: 2},
			expected:  "\ntail\n",
			truncated: true,
		},
		{
			name:     "When the cap equals the lines available it should not report truncation",
			req:      FileRequest{TailLines: 12, MaxLines: 12},
			expected: rendered,
		},
		{
			name:      "When the cap narrows a head window it should report truncation",
			req:       FileRequest{MaxLines: 3},
			expected:  "line01\nline02\nline03\n",
			truncated: true,
		},
		{
			name:     "When the cap is larger than the result it should not report truncation",
			req:      FileRequest{MaxLines: 100},
			expected: rendered,
		},
		{
			name:      "When the cap narrows a head window that an offset already moved it should report truncation",
			req:       FileRequest{LineOffset: 2, MaxLines: 2},
			expected:  "line03\nline04\n",
			truncated: true,
		},
		{
			name:     "When a huge pagination value is given it should not be used to size anything",
			req:      FileRequest{TailLines: 1, LineOffset: 1 << 40},
			expected: "",
		},
		// The edges of the window, where a page either stops holding
		// anything or holds exactly what is left. A reader paging backwards
		// walks onto each of these in turn and has to be able to tell the
		// last page from the one after it.
		{
			name:     "When lineOffset stops one line short of the result it should return the final line",
			req:      FileRequest{LineOffset: 11},
			expected: "tail\n",
		},
		{
			name:     "When lineOffset equals the number of lines it should be an empty success",
			req:      FileRequest{LineOffset: 12},
			expected: "",
		},
		{
			name:     "When tailLines equals the number of lines it should return every line",
			req:      FileRequest{TailLines: 12},
			expected: rendered,
		},
		{
			name:     "When a tail window reaches past the head it should return only the lines that are there",
			req:      FileRequest{TailLines: 3, LineOffset: 10},
			expected: "line01\nline02\n",
		},
		{
			name:     "When an offset leaves one line and tailLines asks for it the window should be that line",
			req:      FileRequest{TailLines: 1, LineOffset: 11},
			expected: "line01\n",
		},
		{
			name:     "When an offset consumes every line a tail window should be an empty success",
			req:      FileRequest{TailLines: 1, LineOffset: 12},
			expected: "",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			p := writeFixture(t, root, "window.log", []byte(body))
			tc.req.Path = p

			chunks, err := collect(newTestFile(t, root), tc.req)
			require.NoError(err)
			require.Equal(tc.expected, content(chunks))

			var truncated bool
			for i, c := range chunks {
				if c.Truncated {
					require.Equal(len(chunks)-1, i, "truncation marks the final content message and no other")
					truncated = true
				}
			}
			require.Equal(tc.truncated, truncated)
		})
	}
}

// TestFileUnterminatedFinalLine pins the rendering of a source that ends
// without a terminator. It is one logical line like any other and is emitted
// with a terminator, which is the same thing the journal source does and what
// makes the two sources count lines identically.
func TestFileUnterminatedFinalLine(t *testing.T) {
	testCases := []struct {
		name     string
		body     string
		req      FileRequest
		expected string
	}{
		{
			name:     "When the source ends without a terminator the final line still ends with one",
			body:     "alpha\nbeta",
			expected: "alpha\nbeta\n",
		},
		{
			name:     "When the source is one unterminated line it should be one line",
			body:     "alpha",
			req:      FileRequest{TailLines: 1},
			expected: "alpha\n",
		},
		{
			name:     "When the source ends with a terminator no extra line is produced",
			body:     "alpha\nbeta\n",
			req:      FileRequest{TailLines: 1},
			expected: "beta\n",
		},
		{
			name:     "When the source is a lone terminator it should be one empty line",
			body:     "\n",
			expected: "\n",
		},
		{
			name:     "When the source holds blank lines they should be counted as content",
			body:     "alpha\n\n\nbeta\n",
			req:      FileRequest{TailLines: 2},
			expected: "\nbeta\n",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			tc.req.Path = writeFixture(t, root, "term.log", []byte(tc.body))
			chunks, err := collect(newTestFile(t, root), tc.req)
			require.NoError(err)
			require.Equal(tc.expected, content(chunks))
		})
	}
}

func TestFileWindowOverflowingPagination(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "overflow.log", []byte("alpha\n"))

	_, err := collect(newTestFile(t, root), FileRequest{
		Path: p, TailLines: 1 << 62, LineOffset: 1 << 62,
	})
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestFileChunking(t *testing.T) {
	t.Run("When the content exceeds one chunk it should be split on a newline boundary", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := strings.Repeat("0123456789\n", 10)
		p := writeFixture(t, root, "chunks.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithChunkBytes(32)), FileRequest{Path: p})
		require.NoError(err)
		require.Greater(len(chunks), 1)
		require.Equal(body, content(chunks))
		for i, c := range chunks[:len(chunks)-1] {
			require.True(strings.HasSuffix(c.Content, "\n"),
				"chunk %d should end on a line boundary while one is available", i)
			require.LessOrEqual(len(c.Content), 32)
		}
	})

	t.Run("When one logical line is longer than a chunk it should be split only on rune boundaries", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// Every rune is three bytes, so a split that ignored rune boundaries
		// would land inside one for almost every chunk size.
		body := strings.Repeat("€", 200) + "\n"
		p := writeFixture(t, root, "long.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithChunkBytes(32)), FileRequest{Path: p})
		require.NoError(err)
		require.Greater(len(chunks), 1)
		require.Equal(body, content(chunks))
		for i, c := range chunks {
			require.True(utf8.ValidString(c.Content), "chunk %d is not valid UTF-8 on its own", i)
			require.LessOrEqual(len(c.Content), 32)
		}
		// A continuation is marked by the absence of a terminator, which is
		// what tells a reader the logical line has not ended.
		require.False(strings.HasSuffix(chunks[0].Content, "\n"))
		require.True(strings.HasSuffix(chunks[len(chunks)-1].Content, "\n"))
	})

	t.Run("When the content divides exactly into chunks the final flag still has a message", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// Four eight-byte lines against a 16-byte chunk: the content divides
		// evenly, which is where a chunker that closed a chunk on reaching the
		// bound would have nowhere left to put the truncation flag.
		body := strings.Repeat("abcdefg\n", 4)
		p := writeFixture(t, root, "exact.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithChunkBytes(16)), FileRequest{Path: p, MaxLines: 3})
		require.NoError(err)
		require.Equal(strings.Repeat("abcdefg\n", 3), content(chunks))
		require.True(chunks[len(chunks)-1].Truncated)
	})

	t.Run("When a rune is wider than the room left in a chunk it should start the next one", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := "ab" + strings.Repeat("\U0001F600", 4) + "\n"
		p := writeFixture(t, root, "wide.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithChunkBytes(minChunkBytes)), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(body, content(chunks))
		for i, c := range chunks {
			require.True(utf8.ValidString(c.Content), "chunk %d is not valid UTF-8 on its own", i)
		}
	})
}

func TestFileLimits(t *testing.T) {
	t.Run("When the window would exceed the byte ceiling it should fail without emitting anything", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := strings.Repeat("0123456789\n", 100)
		p := writeFixture(t, root, "big.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithMaxContentBytes(64)), FileRequest{Path: p})
		require.ErrorIs(err, errors.ErrLogBufferExceeded)
		require.Empty(chunks)
	})

	t.Run("When the window is exactly the byte ceiling it should succeed", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := strings.Repeat("0123456789\n", 10)
		p := writeFixture(t, root, "exactbytes.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithMaxContentBytes(int64(len(body)))), FileRequest{Path: p})
		require.NoError(err)
		require.Equal(body, content(chunks))
	})

	t.Run("When retention exceeds the working buffer it should fail loudly rather than return a short page", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := strings.Repeat("0123456789\n", 100)
		p := writeFixture(t, root, "buffer.log", []byte(body))

		_, err := collect(newTestFile(t, root, WithFileMaxBufferBytes(64)), FileRequest{Path: p})
		require.ErrorIs(err, errors.ErrLogBufferExceeded)
	})

	t.Run("When retention exceeds the line ceiling it should fail loudly", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		body := strings.Repeat("x\n", 100)
		p := writeFixture(t, root, "lines.log", []byte(body))

		_, err := collect(newTestFile(t, root, WithFileMaxLines(8)), FileRequest{Path: p})
		require.ErrorIs(err, errors.ErrLogBufferExceeded)
	})

	t.Run("When a head window is capped the scan should stop without retaining the rest of the file", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// Far more lines than the working buffer would hold, but the capped
		// head window completes long before the budget is reached.
		body := strings.Repeat("0123456789\n", 1000)
		p := writeFixture(t, root, "early.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithFileMaxBufferBytes(256)), FileRequest{Path: p, MaxLines: 4})
		require.NoError(err)
		require.Equal(strings.Repeat("0123456789\n", 4), content(chunks))
		require.True(chunks[len(chunks)-1].Truncated)
	})
}

func TestFileTailEvictionOrderDoesNotExceedBufferLimit(t *testing.T) {
	t.Run("When TailLines is 1 and the buffer barely holds the keep window it should return the last line", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		// Five 20-byte lines. The keep window for TailLines:1 is 2
		// (tail+1 for the cap-detection line). A working-buffer limit of
		// 50 bytes fits two 20-byte lines but not three. Without
		// evict-before-retain, adding line 3 while 1 and 2 are still
		// present spikes to 60 bytes and fails.
		body := strings.Repeat("0123456789abcdefghi\n", 5)
		p := writeFixture(t, root, "tail-evict.log", []byte(body))

		chunks, err := collect(newTestFile(t, root, WithFileMaxBufferBytes(50)), FileRequest{Path: p, TailLines: 1})
		require.NoError(err, "a valid single-line tail must not hit the buffer limit")
		require.Equal("0123456789abcdefghi\n", content(chunks))
	})
}

func TestFileCancellation(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "cancel.log", []byte(strings.Repeat("0123456789\n", 100)))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := collectCtx(ctx, newTestFile(t, root), FileRequest{Path: p})
	require.ErrorIs(err, context.Canceled)
}

func TestFileSinkErrorIsReturnedUnchanged(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "sink.log", []byte(strings.Repeat("0123456789\n", 10)))

	sentinel := fmt.Errorf("transport gone")
	err := newTestFile(t, root, WithChunkBytes(16)).Retrieve(context.Background(),
		FileRequest{Path: p}, func(Chunk) error { return sentinel })
	require.ErrorIs(err, sentinel)
}

func TestFileRequestValidate(t *testing.T) {
	testCases := []struct {
		name string
		req  FileRequest
		err  error
	}{
		{
			name: "When tailLines is negative it should be rejected",
			req:  FileRequest{Path: "/var/log/a", TailLines: -1},
			err:  errors.ErrLogInvalidParameters,
		},
		{
			name: "When lineOffset is negative it should be rejected",
			req:  FileRequest{Path: "/var/log/a", LineOffset: -1},
			err:  errors.ErrLogInvalidParameters,
		},
		{
			name: "When maxLines is negative it should be rejected",
			req:  FileRequest{Path: "/var/log/a", MaxLines: -1},
			err:  errors.ErrLogInvalidParameters,
		},
		{
			name: "When lineOffset is combined with follow it should be rejected",
			req:  FileRequest{Path: "/var/log/a", Follow: true, LineOffset: 1},
			err:  errors.ErrLogInvalidParameters,
		},
		{
			name: "When the path is outside the permitted shape it should be refused as not permitted",
			req:  FileRequest{Path: "relative"},
			err:  errors.ErrLogSourceNotPermitted,
		},
		{
			name: "When the request is well formed it should be accepted",
			req:  FileRequest{Path: "/var/log/a", TailLines: 1, MaxLines: 1},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := tc.req.Validate()
			if tc.err == nil {
				require.NoError(err)
				return
			}
			require.ErrorIs(err, tc.err)
		})
	}
}
