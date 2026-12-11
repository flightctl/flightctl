package logs

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/log"
	"golang.org/x/sys/unix"
)

// PermittedFileRoot is the only directory tree a file retrieval may read from.
//
// It is compiled in and there is no way for a request, a configuration file or
// a caller to add to it. Permitting another tree is a source change here and a
// matching change to the API's own validation list, which is what keeps the
// two from drifting into a root one end admits and the other does not.
const PermittedFileRoot = "/var/log"

// MaxFilePathLength is the longest path this source will consider, matching
// PATH_MAX on the devices it runs on. A longer path cannot name a file that
// exists, so it is refused before any syscall rather than left to fail with
// ENAMETOOLONG.
const MaxFilePathLength = 4096

const (
	// DefaultChunkBytes bounds the decoded log text one emitted chunk carries
	// when the caller sets no other value. The caller owns the real value --
	// it has to be sized against the transport's message bound -- and passes
	// it with WithChunkBytes.
	DefaultChunkBytes = 32 << 10

	// DefaultMaxContentBytes is the decoded log text one retrieval may emit
	// before it fails rather than returning a silently shortened result. It
	// matches the agent link's response byte ceiling; the caller sets its own
	// so the two cannot drift apart unnoticed.
	DefaultMaxContentBytes int64 = 100 << 20

	// readBufferBytes is one read from the source. It is the unit of
	// cancellation as well as of I/O: the retrieval checks for cancellation
	// between reads, so a smaller buffer is a more responsive stop and a
	// larger one is fewer syscalls.
	readBufferBytes = 32 << 10

	// minChunkBytes is the smallest chunk that can always hold one whole
	// UTF-8 rune, which is what lets the chunker guarantee it never splits a
	// code point.
	minChunkBytes = utf8.UTFMax
)

// The follow-phase timings. All three are defaults chosen so that following is
// implementable; none of them ends a healthy session, ends a result, or delays
// data already read.
const (
	// DefaultPollInterval is how often a follow looks for new content and for
	// a rotation. A shorter interval narrows the window in which a writer can
	// truncate and regrow between two polls; no interval closes it.
	DefaultPollInterval = 250 * time.Millisecond

	// DefaultDrainQuantum bounds one uninterrupted pass of reading. Reaching
	// it yields the goroutine and nothing else: it never switches generations,
	// never ends a session, and never defers data already read.
	DefaultDrainQuantum = 50 * time.Millisecond

	// DefaultReplaceGrace is how long a path that does not resolve is
	// tolerated before the session ends. It covers the window between a
	// rotator renaming a file and recreating it; within it the session stays
	// open and keeps delivering whatever the held descriptor still offers.
	DefaultReplaceGrace = 30 * time.Second
)

// permittedFileRoots is the compiled table of roots a file retrieval may read
// from. It is a table rather than a single constant so that permitting a
// second tree is an edit here and nothing else; it is package state rather
// than a field so that no caller can supply its own.
var permittedFileRoots = []string{PermittedFileRoot}

// Chunk is one message of a file retrieval: decoded log text, and the flags
// that ride with it.
//
// A chunk whose Content does not end in a newline continues the same logical
// line, so chunk boundaries never change which lines a reader reconstitutes.
// The flags are metadata about the retrieval and are never content: none of
// them is a logical line and none counts against the line cap.
type Chunk struct {
	// Content is decoded log text, always valid UTF-8 and never split inside
	// a code point. It may be empty on a flag-only message.
	Content string
	// BacklogComplete marks the backlog-to-live transition of a follow.
	BacklogComplete bool
	// Truncated reports that the line cap is why the content stops here,
	// making this the final content message of a successful retrieval.
	Truncated bool
	// Rotated reports the first content read from a replacement file. It is
	// informational and the retrieval continues.
	Rotated bool
}

// Sink receives a file retrieval's chunks in order. Returning an error stops
// the retrieval, and the error is returned to the caller of Retrieve
// unchanged so a transport fault is never reported as a source fault.
type Sink func(Chunk) error

// FileRequest describes one file retrieval. Zero values mean "absent", which
// for every field here widens the result rather than narrowing it.
type FileRequest struct {
	// Path is the absolute device path to read. It must resolve inside a
	// permitted root.
	Path string
	// Follow requests a live stream rather than a finite snapshot.
	Follow bool
	// TailLines bounds the window to that many logical content lines counted
	// from the end of the file. Zero means unset.
	TailLines int64
	// LineOffset offsets the window in logical content lines: from the end of
	// the file when TailLines is set, from the head when it is not.
	LineOffset int64
	// MaxLines is the service's line cap. Zero means unset, which is no cap.
	// Reaching it is a success that reports Truncated, never an error.
	MaxLines int64
}

// Validate reports whether the request is one this source will act on. Every
// failure wraps a sentinel the caller maps onto a distinct reason, and a
// failing request opens nothing.
func (r *FileRequest) Validate() error {
	if err := validateFilePath(r.Path); err != nil {
		return err
	}
	if r.TailLines < 0 {
		return fmt.Errorf("%w: tailLines must be at least 1, got %d", errors.ErrLogInvalidParameters, r.TailLines)
	}
	if r.LineOffset < 0 {
		return fmt.Errorf("%w: lineOffset must not be negative, got %d", errors.ErrLogInvalidParameters, r.LineOffset)
	}
	if r.MaxLines < 0 {
		return fmt.Errorf("%w: maxLines must be at least 1, got %d", errors.ErrLogInvalidParameters, r.MaxLines)
	}
	if r.Follow && r.LineOffset != 0 {
		return fmt.Errorf("%w: lineOffset may not be combined with follow", errors.ErrLogInvalidParameters)
	}
	return nil
}

// validateFilePath holds a raw request path to the shape a permitted path can
// have, before anything is cleaned, resolved or opened.
//
// It is a refusal and not a normalisation. A path carrying a '..' segment is
// rejected even where cleaning would land it back inside the root, because
// the cleaned form is not what the caller wrote and admitting it would make
// the permitted set depend on arithmetic the caller cannot see. The checks
// here are a pre-filter: os.Root is what actually contains the read, and
// nothing here may admit a path os.Root would reject.
func validateFilePath(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("%w: no path was given", errors.ErrLogSourceNotPermitted)
	case len(p) > MaxFilePathLength:
		return fmt.Errorf("%w: path is %d bytes, and the maximum is %d",
			errors.ErrLogSourceNotPermitted, len(p), MaxFilePathLength)
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("%w: path contains a NUL byte", errors.ErrLogSourceNotPermitted)
	case !strings.HasPrefix(p, "/"):
		return fmt.Errorf("%w: path %q is not absolute", errors.ErrLogSourceNotPermitted, trimPath(p))
	case strings.HasSuffix(p, "/"):
		return fmt.Errorf("%w: path %q ends with a separator, which names a directory",
			errors.ErrLogSourceNotPermitted, trimPath(p))
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == ".." {
			return fmt.Errorf("%w: path %q contains a %q segment",
				errors.ErrLogSourceNotPermitted, trimPath(p), "..")
		}
	}
	return nil
}

// contained selects the permitted root a path falls under and returns the
// remainder to resolve inside it.
//
// The comparison is made on the lexically cleaned path and only at a path
// component boundary. Both halves matter: cleaning first means a '.' segment
// or a doubled separator cannot disguise the prefix, and the boundary means
// "/var/logger" is not admitted by the "/var/log" root.
func (f *File) contained(p string) (string, string, error) {
	if err := validateFilePath(p); err != nil {
		return "", "", err
	}
	cleaned := filepath.Clean(p)
	for _, root := range f.roots {
		switch {
		case cleaned == root:
			// The root itself. It resolves inside the permitted tree and is
			// refused one step later, by the regular-file check, so the
			// caller is told it named a directory rather than that it named
			// somewhere forbidden.
			return root, ".", nil
		case strings.HasPrefix(cleaned, root+"/"):
			return root, strings.TrimPrefix(cleaned, root+"/"), nil
		}
	}
	return "", "", fmt.Errorf("%w: path %q resolves to %q, which is outside %s",
		errors.ErrLogSourceNotPermitted, trimPath(p), trimPath(cleaned), strings.Join(f.roots, ", "))
}

// trimPath bounds a path placed in a diagnostic so a message never echoes an
// unbounded string back to the caller.
func trimPath(p string) string {
	const max = 128
	if len(p) <= max {
		return p
	}
	return p[:max] + "..."
}

// File retrieves log content from files inside the permitted roots.
type File struct {
	log   *log.PrefixLogger
	roots []string

	chunkBytes      int
	maxContentBytes int64
	maxBufferBytes  int64
	maxLines        int64
	scanBudget      time.Duration
	pollInterval    time.Duration
	drainQuantum    time.Duration
	replaceGrace    time.Duration
}

// FileOption customises a File. The defaults are the design's budgets.
type FileOption func(*File)

// WithChunkBytes sets how much decoded log text one emitted chunk carries. A
// value below one UTF-8 rune is ignored, because a chunk smaller than that
// could not be split on a rune boundary.
func WithChunkBytes(size int) FileOption {
	return func(f *File) {
		if size >= minChunkBytes {
			f.chunkBytes = size
		}
	}
}

// WithMaxContentBytes sets the decoded log text one retrieval may emit. It is
// the agent's half of the response byte ceiling; reaching it fails the
// retrieval rather than shortening it.
func WithMaxContentBytes(maxBytes int64) FileOption {
	return func(f *File) {
		if maxBytes > 0 {
			f.maxContentBytes = maxBytes
		}
	}
}

// WithFileMaxBufferBytes caps the lines one finite retrieval holds while it
// decides which of them the window selects.
func WithFileMaxBufferBytes(maxBytes int64) FileOption {
	return func(f *File) {
		if maxBytes > 0 {
			f.maxBufferBytes = maxBytes
		}
	}
}

// WithFileMaxLines caps how many logical lines one finite retrieval retains
// while assembling its window.
func WithFileMaxLines(maxLines int64) FileOption {
	return func(f *File) {
		if maxLines > 0 {
			f.maxLines = maxLines
		}
	}
}

// WithFileScanBudget shortens the wall-clock budget for assembling one finite
// selection. A budget longer than DefaultScanBudget is ignored: the ceiling is
// fixed.
func WithFileScanBudget(budget time.Duration) FileOption {
	return func(f *File) {
		if budget > 0 && budget < DefaultScanBudget {
			f.scanBudget = budget
		}
	}
}

// WithPollInterval sets how often a follow looks for new content and for a
// rotation.
func WithPollInterval(interval time.Duration) FileOption {
	return func(f *File) {
		if interval > 0 {
			f.pollInterval = interval
		}
	}
}

// WithDrainQuantum sets how long one uninterrupted pass of reading may run
// before the follow yields and resumes the same descriptor.
func WithDrainQuantum(quantum time.Duration) FileOption {
	return func(f *File) {
		if quantum > 0 {
			f.drainQuantum = quantum
		}
	}
}

// WithReplaceGrace sets how long a path that does not resolve is tolerated
// before a follow ends.
func WithReplaceGrace(grace time.Duration) FileOption {
	return func(f *File) {
		if grace > 0 {
			f.replaceGrace = grace
		}
	}
}

// NewFile returns a file log source reading only from the compiled permitted
// roots.
func NewFile(logger *log.PrefixLogger, opts ...FileOption) *File {
	f := &File{
		log:             logger,
		roots:           permittedFileRoots,
		chunkBytes:      DefaultChunkBytes,
		maxContentBytes: DefaultMaxContentBytes,
		maxBufferBytes:  int64(DefaultMaxBufferBytes),
		maxLines:        DefaultMaxLines,
		scanBudget:      DefaultScanBudget,
		pollInterval:    DefaultPollInterval,
		drainQuantum:    DefaultDrainQuantum,
		replaceGrace:    DefaultReplaceGrace,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// fileSource is one admitted generation of a followed or read file: the
// descriptor, the decoder reading it, and where in it the retrieval has got
// to.
type fileSource struct {
	root *os.Root
	// rel is the name inside root. A replacement is looked for under the same
	// name through the same root, so a rotation can never widen the permitted
	// set or re-resolve the request path against a different tree.
	rel  string
	path string
	fh   *os.File
	dec  *decoder
	// info is the fstat taken on this descriptor at admission. It is the
	// file's identity -- os.SameFile compares the device and inode it holds --
	// and not a cached size.
	info os.FileInfo
	// off is the read offset in source bytes, not decoded ones.
	off int64
}

// close releases the descriptor and the root.
func (s *fileSource) close() {
	s.closeFile()
	if s.root != nil {
		_ = s.root.Close()
		s.root = nil
	}
}

// closeFile releases the descriptor alone, keeping the root open for the
// generation that follows.
func (s *fileSource) closeFile() {
	if s.fh != nil {
		_ = s.fh.Close()
		s.fh = nil
	}
}

// admit opens a path and runs every check that decides whether its content
// may be returned at all: containment, regular-file, and text classification.
//
// It returns the decoded text of the classification sample along with the
// source, because that sample is the first content of the retrieval and
// reading or transcoding it twice would be both wasteful and a second chance
// for the two reads to disagree.
func (f *File) admit(path string, live bool) (*fileSource, string, error) {
	root, rel, err := f.contained(path)
	if err != nil {
		return nil, "", err
	}

	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, "", fmt.Errorf("%w: permitted root %s could not be opened: %w",
			openReason(err), root, err)
	}

	src := &fileSource{root: r, rel: rel, path: path}
	head, err := f.openGeneration(src, live)
	if err != nil {
		src.close()
		return nil, "", err
	}
	return src, head, nil
}

// openGeneration opens the source's name through its existing root and runs
// every admission check against the descriptor it actually opened.
//
// It is the same sequence for the first generation and for every replacement,
// which is the point: continuation never widens what may be read, so a file
// swapped in mid-session faces the containment, regular-file and text checks
// the original faced.
//
// live reports that more bytes of this generation will arrive, which is what
// separates a classification sample ending mid-sequence from a truncated file.
func (f *File) openGeneration(src *fileSource, live bool) (string, error) {
	path := src.path
	// O_NONBLOCK so that opening a FIFO succeeds immediately instead of
	// waiting for a writer that may never arrive. The descriptor is checked
	// below and closed if it is not a regular file; the flag is cleared
	// before any read of one that is.
	fh, err := src.root.OpenFile(src.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", openReason(err), trimPath(path), err)
	}
	src.closeFile()
	src.fh = fh
	src.off = 0

	// Stat the descriptor and not the path. The path could name something
	// else by now; this descriptor is what will be read, so it is what has to
	// be a regular file. The check closes the window between deciding and
	// reading, and it is load-bearing for containment rather than mere input
	// validation: os.Root contains the name resolution but does not stop a
	// FIFO, a device node or a /proc file reached inside the tree.
	src.info, err = src.fh.Stat()
	if err != nil {
		return "", fmt.Errorf("%w: %s could not be stat'd: %w",
			errors.ErrLogSourceNotReadable, trimPath(path), err)
	}
	if !src.info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is %s",
			errors.ErrLogSourceNotRegularFile, trimPath(path), src.info.Mode().Type())
	}

	// A regular file never blocks on read, so the flag has done its work and
	// is cleared rather than left to change read semantics.
	if _, err := unix.FcntlInt(src.fh.Fd(), unix.F_SETFL, 0); err != nil {
		return "", fmt.Errorf("%w: %s could not be set blocking: %w",
			errors.ErrLogSourceNotReadable, trimPath(path), err)
	}

	end := src.info.Size()
	if live {
		// A followed generation has no end, so the sample is never the whole
		// of it and a sequence it stops inside is a read boundary.
		end = -1
	}
	return f.classifySource(src, path, end)
}

// reclassify rewinds the held descriptor and runs the text admission checks
// again, for a writer that truncated the file in place.
//
// The content after a truncation is a new generation on the same descriptor:
// its encoding is whatever the writer has started writing, and reading it
// under the previous generation's assumptions is how a rotation between
// differently encoded files produces a spliced or mojibake line.
func (f *File) reclassify(src *fileSource) (string, error) {
	if _, err := src.fh.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("%w: %s could not be rewound: %w",
			errors.ErrLogSourceNotReadable, trimPath(src.path), err)
	}
	src.off = 0
	return f.classifySource(src, src.path, -1)
}

// classifySource reads the admission sample and decides whether the source is
// text, leaving the source positioned after what it read.
func (f *File) classifySource(src *fileSource, path string, end int64) (string, error) {
	// Bounded by the region as well as by the sample size, so classification
	// never reads past the fixed end a finite retrieval committed to. A
	// negative end means the region is open: a followed source grows, so
	// there is no end to stop short of.
	size := int64(ClassifySampleBytes)
	if end >= 0 && end < size {
		size = max(end, 0)
	}
	sample := make([]byte, size)
	n, err := io.ReadFull(src.fh, sample)
	switch {
	case err == nil:
	case stderrors.Is(err, io.EOF), stderrors.Is(err, io.ErrUnexpectedEOF):
		// Short read: the sample is the whole source.
	default:
		return "", fmt.Errorf("%w: %s could not be read: %w",
			errors.ErrLogSourceNotReadable, trimPath(path), err)
	}
	src.off = int64(n)

	// The sample is the whole region exactly when it reached the fixed end;
	// only then is a sequence it ends mid-way through malformed rather than
	// merely unfinished. An open region is never whole.
	dec, head, err := classify(sample[:n], end >= 0 && src.off >= end)
	if err != nil {
		return "", fmt.Errorf("%s: %w", trimPath(path), err)
	}
	src.dec = dec
	if f.log != nil {
		f.log.Debugf("File log source admitted %s as %s", trimPath(path), dec.enc)
	}
	return head, nil
}

// openReason maps a failed open onto the outcome the caller reports.
//
// The default is a containment refusal, which is deliberate. os.Root reports
// an escape with an error of its own making rather than with an errno -- a
// symlink pointing out of the tree, or an absolute one, fails with "path
// escapes from parent" and matches no fs sentinel. Treating every non-errno
// failure as a refusal therefore names escapes correctly without matching on
// the text of an error the standard library is free to reword, and it fails
// closed for anything new.
func openReason(err error) error {
	switch {
	case stderrors.Is(err, fs.ErrNotExist):
		return errors.ErrNotFound
	case stderrors.Is(err, fs.ErrPermission):
		return errors.ErrLogSourceNotReadable
	}
	var errno syscall.Errno
	if stderrors.As(err, &errno) {
		// A real kernel condition: the name resolved inside the tree and the
		// open failed for an ordinary I/O reason.
		return errors.ErrLogSourceNotReadable
	}
	return errors.ErrLogSourceNotPermitted
}

// Retrieve reads the requested window of a file and hands it to sink.
//
// It either emits exactly the window asked for, a shorter one because the file
// is exhausted or the line cap bit, or it returns an error having emitted
// nothing. A finite read never returns a short or shifted page as a success: a
// budget reached before the window is assembled is an error, and the caller
// reports that rather than the lines it happened to collect.
func (f *File) Retrieve(ctx context.Context, req FileRequest, sink Sink) error {
	if sink == nil {
		return fmt.Errorf("%w: no sink was given", errors.ErrLogInvalidParameters)
	}
	if err := req.Validate(); err != nil {
		return err
	}
	// An already-cancelled request opens no source. The caller has fixed this
	// outcome already, and admitting one would spend a descriptor and a stat
	// to discover it.
	if err := ctx.Err(); err != nil {
		return err
	}
	if req.Follow {
		return f.follow(ctx, req, sink)
	}

	// The budget covers assembling the whole finite selection and ends at
	// completion rather than at first output, so a file large enough to take
	// longer fails loudly instead of returning part of a page.
	scanCtx, cancel := context.WithTimeout(ctx, f.scanBudget)
	defer cancel()

	src, head, err := f.admit(req.Path, false)
	if err != nil {
		return err
	}
	defer src.close()

	lines, truncated, err := f.scan(ctx, scanCtx, src, head, req)
	if err != nil {
		return err
	}

	// Evaluated on what is about to be emitted and only on that: lines the
	// offset skipped and lines the cap removed were never part of this
	// response. Because the window is assembled before the first byte goes
	// out, the ceiling is always reached before any content is sent.
	if total := contentBytes(lines); total > f.maxContentBytes {
		return fmt.Errorf("%w: the response would carry %d bytes of log text, and the maximum is %d",
			errors.ErrLogBufferExceeded, total, f.maxContentBytes)
	}

	w := newChunkWriter(sink, f.chunkBytes, f.maxContentBytes)
	for _, line := range lines {
		if err := w.write(line + "\n"); err != nil {
			return err
		}
	}
	return w.flush(truncated)
}

// scan reads the fixed region of the source and returns the selected window,
// reporting whether the line cap is why it stops where it does.
//
// The region is fixed at admission: the retrieval reads to the size the
// descriptor had when it was stat'd and no further, so a file being appended
// to while it is read yields a point-in-time page rather than an unbounded
// one.
//
// The scan is forward and complete rather than a seek to near the end. Every
// byte the window could contain passes through the same strict decoder, which
// is what a reverse read cannot offer: a UTF-16 or UTF-32 source has no
// self-synchronising boundary to seek to, and starting partway through one
// would either lose the validation or produce a shifted page.
func (f *File) scan(ctx, scanCtx context.Context, src *fileSource, head string, req FileRequest) ([]string, bool, error) {
	win, err := newWindow(req, f.maxBufferBytes, f.maxLines)
	if err != nil {
		return nil, false, err
	}

	rd := newReader(f, src)
	if err := rd.push(head, win.add); err != nil {
		return nil, false, err
	}
	// A window completed before the end of the region is the whole answer, so
	// the scan stops there: the bytes after it are neither returned nor
	// validated, and reading them would only be to discard them.
	if _, err := rd.pump(ctx, scanCtx, src.info.Size(), readUntilEnd,
		func() bool { return win.done }, win.add); err != nil {
		return nil, false, err
	}

	// A window that stopped early leaves the decoder mid-stream rather than
	// finished, so finalising it would report a perfectly ordinary partial
	// sequence as malformed input.
	if !win.done {
		if err := rd.finish(win.add); err != nil {
			return nil, false, err
		}
	}

	if err := scanAlive(ctx, scanCtx, f.scanBudget); err != nil {
		return nil, false, err
	}
	lines, truncated := win.window()
	return lines, truncated, nil
}

// readUntilEnd is the pump deadline that never expires: a finite scan has a
// fixed end to reach and nothing to yield to.
var readUntilEnd = time.Time{}

// reader reads one source, decodes it, and hands complete logical lines on.
//
// It holds the pieces that survive a generation boundary intact -- the split
// of a stream into lines -- separately from the ones that must not, which the
// decoder owns, so that resetting one cannot silently reset the other.
type reader struct {
	f     *File
	src   *fileSource
	buf   []byte
	split lineSplitter
}

func newReader(f *File, src *fileSource) *reader {
	return &reader{f: f, src: src, buf: make([]byte, readBufferBytes),
		split: lineSplitter{maxBytes: f.maxBufferBytes}}
}

// push feeds already-decoded text through the line split.
func (r *reader) push(text string, emit func(string) error) error {
	return r.split.push(text, emit)
}

// pump reads from the source's current offset towards end, handing every
// complete logical line to emit, and reports whether it reached the end.
//
// It returns false only when the deadline expired with content still to read.
// Distinguishing that from the end is the whole contract: a caller that
// treated a yield as an end would act on a rotation check while bytes of the
// current generation were still unread.
//
// end bounds a finite region; a negative end reads until the source itself
// reports EOF. A zero deadline never expires. stop, when given, ends the pump
// as soon as the caller has all it needs.
func (r *reader) pump(ctx, scanCtx context.Context, end int64, deadline time.Time,
	stop func() bool, emit func(string) error) (bool, error) {
	for {
		if stop != nil && stop() {
			return true, nil
		}
		if end >= 0 && r.src.off >= end {
			return true, nil
		}
		if err := scanAlive(ctx, scanCtx, r.f.scanBudget); err != nil {
			return false, err
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return false, nil
		}

		want := int64(len(r.buf))
		if end >= 0 {
			if remaining := end - r.src.off; remaining < want {
				want = remaining
			}
		}
		n, err := r.src.fh.Read(r.buf[:want])
		if n > 0 {
			r.src.off += int64(n)
			// Never finalised here, however close to end this read lands.
			// Reaching a region's end is not the same as reaching the end of
			// the generation: a follow's backlog ends where the file happened
			// to be when the session opened, and a writer caught mid-character
			// leaves a sequence the next bytes complete. Only finish decides
			// that no more bytes are coming, and only a finite read calls it.
			text, decodeErr := r.src.dec.decode(r.buf[:n], false)
			if decodeErr != nil {
				return false, decodeErr
			}
			if err := r.push(text, emit); err != nil {
				return false, err
			}
		}
		if err != nil {
			if stderrors.Is(err, io.EOF) {
				return true, nil
			}
			return false, fmt.Errorf("%w: reading %s: %w",
				errors.ErrLogSourceNotReadable, trimPath(r.src.path), err)
		}
		if n == 0 {
			// No progress and no error: the source is shorter than its stat
			// said, which is the end of the region as far as this read is
			// concerned.
			return true, nil
		}
	}
}

// finish ends the current generation: it finalises the decoder, so a sequence
// still carried is malformed rather than merely unfinished, and flushes the
// unterminated trailing line, because a source that ends without a terminator
// still ends with a line.
func (r *reader) finish(emit func(string) error) error {
	text, err := r.src.dec.decode(nil, true)
	if err != nil {
		return err
	}
	if err := r.push(text, emit); err != nil {
		return err
	}
	return r.split.flush(emit)
}

// scanAlive reports why a scan may not continue: the caller gave up, or the
// agent's own budget expired. They are different outcomes -- only the second
// is a device-side timeout the caller is told about -- so they are told apart
// here rather than collapsed into one cancelled context.
func scanAlive(ctx, scanCtx context.Context, budget time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scanCtx.Err() != nil {
		return fmt.Errorf("%w: scan budget of %s expired", errors.ErrLogScanIncomplete, budget)
	}
	return nil
}

// contentBytes is what these lines cost against the byte ceiling: the decoded
// text as a reader reconstitutes it, each line plus the terminator sent with
// it. Nothing else is charged.
func contentBytes(lines []string) int64 {
	var total int64
	for _, line := range lines {
		total += int64(len(line)) + 1
	}
	return total
}

// lineSplitter turns a stream of decoded text into logical content lines,
// holding the unterminated remainder until its terminator arrives or the
// generation ends.
type lineSplitter struct {
	partial strings.Builder
	// maxBytes bounds the unterminated remainder. A writer appending without
	// terminators would otherwise accumulate here without limit, which is the
	// one place in a follow that grows with the source rather than with the
	// window. Zero is unbounded.
	maxBytes int64
}

// push hands every complete line in text to emit and retains the rest.
func (s *lineSplitter) push(text string, emit func(string) error) error {
	for {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			s.partial.WriteString(text)
			if s.maxBytes > 0 && int64(s.partial.Len()) > s.maxBytes {
				return fmt.Errorf("%w: one logical line reached %d bytes with no terminator, and the maximum is %d",
					errors.ErrLogBufferExceeded, s.partial.Len(), s.maxBytes)
			}
			return nil
		}
		line := text[:i]
		if s.partial.Len() > 0 {
			s.partial.WriteString(line)
			line = s.partial.String()
			s.partial.Reset()
		}
		if err := emit(line); err != nil {
			return err
		}
		text = text[i+1:]
	}
}

// flush hands over the held remainder as one final logical line. A source that
// ends without a terminator has a last line like any other, counted once.
//
// Nothing of a held remainder has been emitted when this is called: only
// complete lines are ever handed on, so a partial line is flushed whole here
// and can never be spliced onto, or duplicated by, the generation that
// follows.
func (s *lineSplitter) flush(emit func(string) error) error {
	if s.partial.Len() == 0 {
		return nil
	}
	line := s.partial.String()
	s.partial.Reset()
	return emit(line)
}

// window selects the requested lines out of a stream of them while retaining
// only what the selection can still need.
//
// Nothing here is sized from the request. tailLines and lineOffset are the
// caller's numbers and may be enormous, so the retained set grows by appending
// and is bounded by the source's own budgets, which fail loudly rather than
// returning a short page.
type window struct {
	// headAnchored selects the no-tailLines form: skip from the head and keep
	// what the cap allows.
	headAnchored bool
	// skip is how many lines the head form drops before it retains any.
	skip int64
	// keep is the most lines retained at once. Zero is unbounded.
	keep int64
	// tail and offset are the end-anchored window, with the cap already
	// applied to tail.
	tail, offset int64
	// capBinds records that the cap narrowed the requested window, which is
	// the only way a successful result can be truncated.
	capBinds bool

	lines   []string
	skipped int64
	dropped bool
	more    bool
	done    bool

	bytes    int64
	maxBytes int64
	maxLines int64
}

func newWindow(req FileRequest, maxBytes, maxLines int64) (*window, error) {
	w := &window{maxBytes: maxBytes, maxLines: maxLines}
	if req.TailLines == 0 {
		w.headAnchored = true
		w.skip = req.LineOffset
		w.keep = req.MaxLines
		return w, nil
	}

	w.tail = req.TailLines
	w.offset = req.LineOffset
	if req.MaxLines > 0 && w.tail > req.MaxLines {
		w.tail = req.MaxLines
		w.capBinds = true
	}
	need, ok := addInt64(w.tail, w.offset)
	if !ok {
		return nil, fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
	}
	// One line beyond the window, purely to learn whether the cap bit. Having
	// it proves a line older than the window exists, which is what separates a
	// page the cap shortened from one that is short because that is all there
	// was.
	if w.keep, ok = addInt64(need, 1); !ok {
		return nil, fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
	}
	return w, nil
}

// add offers one logical line to the window.
func (w *window) add(line string) error {
	if w.headAnchored {
		if w.skipped < w.skip {
			w.skipped++
			return nil
		}
		if w.keep > 0 && int64(len(w.lines)) >= w.keep {
			// The window is already complete and this line proves the cap is
			// why it stops. Nothing further can change the answer, so the scan
			// ends here rather than reading the rest of the file to discard it.
			w.more = true
			w.done = true
			return nil
		}
		return w.retain(line)
	}

	// Evict before retaining so the byte and line counts reflect the
	// final window size, not a transient spike that includes both the
	// departing and the arriving line.
	for int64(len(w.lines)) >= w.keep {
		w.bytes -= int64(len(w.lines[0])) + 1
		w.lines = w.lines[1:]
		w.dropped = true
	}
	return w.retain(line)
}

func (w *window) retain(line string) error {
	w.bytes += int64(len(line)) + 1
	if w.maxBytes > 0 && w.bytes > w.maxBytes {
		return fmt.Errorf("%w: the retained lines reached %d bytes, and the maximum is %d",
			errors.ErrLogBufferExceeded, w.bytes, w.maxBytes)
	}
	if w.maxLines > 0 && int64(len(w.lines)) >= w.maxLines {
		return fmt.Errorf("%w: the retained lines reached %d, and the maximum is %d",
			errors.ErrLogBufferExceeded, int64(len(w.lines))+1, w.maxLines)
	}
	w.lines = append(w.lines, line)
	return nil
}

// window returns the selected lines and whether the cap is why they stop.
func (w *window) window() ([]string, bool) {
	if w.headAnchored {
		return w.lines, w.more
	}
	selected := TailWindow(w.lines, w.tail, w.offset)
	// The cap truncated only if the uncapped window would have reached
	// further back, which the retained set proves either by having dropped a
	// line or by holding the probe line beyond the window.
	truncated := w.capBinds && (w.dropped || int64(len(w.lines)) > w.tail+w.offset)
	return selected, truncated
}

// chunkWriter hands decoded log text to a Sink in bounded pieces.
//
// It never splits a code point and never emits a byte it has not counted. A
// chunk is closed when adding more would exceed the bound -- not when it
// reaches it exactly -- so the buffer still holds the end of the content when
// the retrieval finishes, which is what lets the final flag land on the
// message that actually carries the last line.
type chunkWriter struct {
	sink    Sink
	limit   int
	ceiling int64
	sent    int64
	buf     strings.Builder
	// rotated is set when a replacement generation has begun and no content
	// from it has been emitted yet. A flag describes the content it travels
	// with, so it waits for content: a flag-only message would be a record a
	// reader has to treat as neither content nor an outcome.
	rotated bool
}

func newChunkWriter(sink Sink, limit int, ceiling int64) *chunkWriter {
	if limit < minChunkBytes {
		limit = minChunkBytes
	}
	return &chunkWriter{sink: sink, limit: limit, ceiling: ceiling}
}

// write appends decoded text, emitting whole chunks as the bound requires.
//
// A boundary already in the buffer is preferred over splitting the text being
// added, so a chunk ends on a line boundary wherever the content offers one
// and a reader never has to buffer waiting for a terminator. Splitting happens
// only when one logical line is longer than the whole bound, and then only at
// a rune boundary.
func (w *chunkWriter) write(s string) error {
	for len(s) > 0 {
		if w.buf.Len()+len(s) <= w.limit {
			w.buf.WriteString(s)
			return nil
		}
		if w.buf.Len() > 0 {
			if err := w.emitBuffered(Chunk{}); err != nil {
				return err
			}
			continue
		}
		// The buffer is empty and this text alone overruns the bound. s always
		// starts on a rune boundary and the bound is at least one rune wide,
		// so the cut is always past the first byte and the loop makes progress.
		cut := runeBoundary(s, w.limit)
		w.buf.WriteString(s[:cut])
		s = s[cut:]
		if err := w.emitBuffered(Chunk{}); err != nil {
			return err
		}
	}
	return nil
}

// pendRotated marks the next message carrying content as the first from a
// replacement generation. It stays pending until such a message exists, so a
// rotation into a file that is still empty is announced when its first content
// arrives rather than against content from the generation before it.
func (w *chunkWriter) pendRotated() { w.rotated = true }

// flush emits whatever is buffered as the final content message, carrying the
// truncation flag when the line cap is why the content stops.
func (w *chunkWriter) flush(truncated bool) error {
	if w.buf.Len() == 0 && !truncated {
		return nil
	}
	return w.emitBuffered(Chunk{Truncated: truncated})
}

// marker emits a flag-only message with no content, which is how the
// backlog-to-live transition of a follow is announced. Anything buffered goes
// first, so the marker never overtakes content it should follow.
func (w *chunkWriter) marker(flags Chunk) error {
	if w.buf.Len() > 0 {
		if err := w.emitBuffered(Chunk{}); err != nil {
			return err
		}
	}
	return w.sink(flags)
}

// emitBuffered sends the buffer as one message.
func (w *chunkWriter) emitBuffered(flags Chunk) error {
	chunk := Chunk{
		Content:   w.buf.String(),
		Truncated: flags.Truncated,
		Rotated:   w.rotated && w.buf.Len() > 0,
	}
	w.buf.Reset()
	if chunk.Rotated {
		w.rotated = false
	}

	w.sent += int64(len(chunk.Content))
	if w.ceiling > 0 && w.sent > w.ceiling {
		return fmt.Errorf("%w: the response reached %d bytes of log text, and the maximum is %d",
			errors.ErrLogBufferExceeded, w.sent, w.ceiling)
	}
	return w.sink(chunk)
}

// runeBoundary returns the largest offset at or below max that starts a rune,
// so a chunk never ends inside a code point.
func runeBoundary(s string, max int) int {
	if len(s) <= max {
		return len(s)
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}
