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
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/log"
	"golang.org/x/sys/unix"
)

const (
	// PermittedFileRoot is the only directory tree a file log request may name.
	PermittedFileRoot = "/var/log"
	// MaxFilePathLength bounds a file log path.
	MaxFilePathLength = devicelogs.MaxPathLength
)

const (
	readBufferBytes = 32 << 10
)

const (
	// DefaultPollInterval is how often a followed file is checked for new
	// content once the held descriptor has returned EOF.
	DefaultPollInterval = 250 * time.Millisecond
	// DefaultDrainQuantum bounds one uninterrupted drain so a busy writer
	// cannot starve cancellation.
	DefaultDrainQuantum = 50 * time.Millisecond
	// DefaultReplaceGrace is how long a rotating writer may leave the path
	// absent before the session ends.
	DefaultReplaceGrace = 30 * time.Second
)

// permittedFileRoots is package state rather than a field, so no caller can
// supply its own root.
var permittedFileRoots = []string{PermittedFileRoot}

// readUntilEnd is the zero deadline, meaning a pump that never yields.
var readUntilEnd time.Time

// FileRequest is a validated file log query.
type FileRequest struct {
	Path       string
	Follow     bool
	TailLines  int64
	LineOffset int64
	MaxLines   int64
}

// Validate reports why the request may not be served.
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

func trimPath(p string) string {
	const max = 128
	if len(p) <= max {
		return p
	}
	return strings.ToValidUTF8(p[:max], "") + "..."
}

// validateFilePath judges the path as written, without touching the
// filesystem. It refuses rather than normalises: a path that cleans back into
// the root after a parent segment is still refused, because accepting it would
// mean the written path and the opened path are different things.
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

// File reads log files confined to the permitted root.
type File struct {
	log             *log.PrefixLogger
	roots           []string
	chunkBytes      int
	maxContentBytes int64
	maxBufferBytes  int64
	maxLines        int64
	scanBudget      time.Duration
	pollInterval    time.Duration
	drainQuantum    time.Duration
	replaceGrace    time.Duration
}

type FileOption func(*File)

func WithChunkBytes(bytes int) FileOption {
	return func(f *File) {
		if bytes >= minChunkBytes {
			f.chunkBytes = bytes
		}
	}
}

func WithMaxContentBytes(bytes int64) FileOption {
	return func(f *File) {
		if bytes > 0 {
			f.maxContentBytes = bytes
		}
	}
}

func WithFileMaxBufferBytes(bytes int64) FileOption {
	return func(f *File) {
		if bytes > 0 {
			f.maxBufferBytes = bytes
		}
	}
}

func WithFileMaxLines(lines int64) FileOption {
	return func(f *File) {
		if lines > 0 {
			f.maxLines = lines
		}
	}
}

// WithFileScanBudget shortens the scan budget. A longer value is ignored.
func WithFileScanBudget(d time.Duration) FileOption {
	return func(f *File) {
		if d > 0 && d < DefaultScanBudget {
			f.scanBudget = d
		}
	}
}

func WithPollInterval(d time.Duration) FileOption {
	return func(f *File) {
		if d > 0 {
			f.pollInterval = d
		}
	}
}

func WithDrainQuantum(d time.Duration) FileOption {
	return func(f *File) {
		if d > 0 {
			f.drainQuantum = d
		}
	}
}

func WithReplaceGrace(d time.Duration) FileOption {
	return func(f *File) {
		if d > 0 {
			f.replaceGrace = d
		}
	}
}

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

// fileSource is one generation of the named file: the descriptor actually
// opened, the decoder reading it and the identity it was admitted with.
type fileSource struct {
	root *os.Root
	rel  string
	path string
	fh   *os.File
	dec  *decoder
	// info is the stat taken on the descriptor at admission. It is identity,
	// not a cached size.
	info os.FileInfo
	// off counts source bytes, not decoded ones.
	off int64
}

func (s *fileSource) close() {
	if s == nil {
		return
	}
	if s.fh != nil {
		_ = s.fh.Close()
	}
	if s.root != nil {
		_ = s.root.Close()
	}
}

// contained resolves p inside one of the permitted roots.
func (f *File) contained(p string) (string, string, error) {
	if err := validateFilePath(p); err != nil {
		return "", "", err
	}
	cleaned := filepath.Clean(p)
	for _, root := range f.roots {
		if cleaned == root {
			// The root itself resolves inside the tree and is refused one step
			// later by the regular-file check, so the caller is told it named a
			// directory rather than somewhere forbidden.
			return root, ".", nil
		}
		if strings.HasPrefix(cleaned, root+"/") {
			return root, strings.TrimPrefix(cleaned, root+"/"), nil
		}
	}
	return "", "", fmt.Errorf("%w: path %q resolves to %q, which is outside %s",
		errors.ErrLogSourceNotPermitted, trimPath(p), trimPath(cleaned), strings.Join(f.roots, ", "))
}

// openReason decides whether a failed open is a refusal or a readability
// problem. os.Root reports an escape with a non-errno error matching no fs
// sentinel, so every non-errno failure is treated as a containment refusal:
// that is correct for escaping and absolute symlinks without matching on error
// text, and fails closed for anything new.
func openReason(err error) error {
	switch {
	case stderrors.Is(err, fs.ErrNotExist):
		return errors.ErrNotFound
	case stderrors.Is(err, fs.ErrPermission):
		return errors.ErrLogSourceNotReadable
	}
	var errno syscall.Errno
	if stderrors.As(err, &errno) {
		return errors.ErrLogSourceNotReadable
	}
	return errors.ErrLogSourceNotPermitted
}

func (f *File) admit(path string, live bool) (*fileSource, string, error) {
	root, rel, err := f.contained(path)
	if err != nil {
		return nil, "", err
	}
	handle, err := os.OpenRoot(root)
	if err != nil {
		return nil, "", fmt.Errorf("%w: permitted root %s could not be opened: %w", openReason(err), root, err)
	}
	src := &fileSource{root: handle, rel: rel, path: path}
	head, err := f.openGeneration(src, live)
	if err != nil {
		src.close()
		return nil, "", err
	}
	return src, head, nil
}

// openGeneration runs identically for the first generation and every
// replacement, so continuing across a rotation can never widen what may be
// read.
func (f *File) openGeneration(src *fileSource, live bool) (string, error) {
	// O_NONBLOCK so opening a FIFO returns immediately instead of waiting for
	// a writer; the flag is cleared once the entry is known to be regular.
	fh, err := src.root.OpenFile(src.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", openReason(err), trimPath(src.path), err)
	}
	if src.fh != nil {
		_ = src.fh.Close()
	}
	src.fh = fh
	src.off = 0

	info, err := src.fh.Stat()
	if err != nil {
		return "", fmt.Errorf("%w: %s could not be stat'd", errors.ErrLogSourceNotReadable, trimPath(src.path))
	}
	if !info.Mode().IsRegular() {
		// os.Root contains name resolution but does not stop a FIFO, a device
		// node or a /proc file reached inside the tree.
		return "", fmt.Errorf("%w: %s is %s", errors.ErrLogSourceNotRegularFile, trimPath(src.path), info.Mode().Type())
	}
	src.info = info

	if _, err := unix.FcntlInt(src.fh.Fd(), unix.F_SETFL, 0); err != nil {
		return "", fmt.Errorf("%w: %s could not be set blocking", errors.ErrLogSourceNotReadable, trimPath(src.path))
	}

	end := info.Size()
	if live {
		end = -1
	}
	return f.classifySource(src, end)
}

func (f *File) classifySource(src *fileSource, end int64) (string, error) {
	size := ClassifySampleBytes
	if end >= 0 && end < int64(size) {
		size = int(max(end, 0))
	}
	sample := make([]byte, size)
	n, err := io.ReadFull(src.fh, sample)
	if err != nil && !stderrors.Is(err, io.EOF) && !stderrors.Is(err, io.ErrUnexpectedEOF) {
		return "", fmt.Errorf("%w: %s could not be read", errors.ErrLogSourceNotReadable, trimPath(src.path))
	}
	src.off = int64(n)

	dec, text, err := classify(sample[:n], end >= 0 && src.off >= end)
	if err != nil {
		return "", fmt.Errorf("%s: %w", trimPath(src.path), err)
	}
	src.dec = dec
	f.log.Debugf("File log source admitted %s as %s", trimPath(src.path), dec.enc)
	return text, nil
}

// reclassify restarts the generation in place after a truncation.
func (f *File) reclassify(src *fileSource) (string, error) {
	if _, err := src.fh.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("%w: %s could not be rewound", errors.ErrLogSourceNotReadable, trimPath(src.path))
	}
	src.off = 0
	return f.classifySource(src, -1)
}

// Retrieve serves one file log request.
func (f *File) Retrieve(ctx context.Context, req FileRequest, sink Sink) error {
	if sink == nil {
		return fmt.Errorf("%w: no sink was given", errors.ErrLogInvalidParameters)
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		// An already-cancelled request opens no source.
		return err
	}
	if req.Follow {
		return f.follow(ctx, req, sink)
	}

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
	// The ceiling is judged on what is about to be emitted and only on that:
	// lines skipped by the offset or dropped by the cap were never part of the
	// response. Assembling the window first is what makes that possible before
	// any content has been sent.
	if size := contentBytes(lines); size > f.maxContentBytes {
		return fmt.Errorf("%w: the response would carry %d bytes of log text, and the maximum is %d",
			errors.ErrLogBufferExceeded, size, f.maxContentBytes)
	}

	w := newChunkWriter(sink, f.chunkBytes, f.maxContentBytes)
	for _, line := range lines {
		if err := w.write(line + "\n"); err != nil {
			return err
		}
	}
	return w.flush(truncated)
}

func contentBytes(lines []string) int64 {
	var total int64
	for _, line := range lines {
		total += int64(len(line)) + 1
	}
	return total
}

// scan reads the admitted region forward and keeps only the window. It never
// seeks near the end: every byte the window could contain passes the same
// strict decoder, and UTF-16 and UTF-32 have no self-synchronising boundary to
// seek to.
func (f *File) scan(ctx, scanCtx context.Context, src *fileSource, head string, req FileRequest) ([]string, bool, error) {
	win, err := newWindow(req, f.maxBufferBytes, f.maxLines)
	if err != nil {
		return nil, false, err
	}
	rd := newReader(f, src)
	// A head page stops at its own size: once it holds everything it will
	// return, the splitter reports that something follows rather than
	// assembling the line that would have proved it.
	rd.split.full = win.full
	rd.split.remainder = win.noteRemainder
	// The classification sample is the first content; it is never read or
	// transcoded twice.
	if err := rd.push(head, win.add); err != nil {
		return nil, false, err
	}
	// The region is fixed at admission, so a file appended to during the scan
	// still yields a point-in-time page.
	if _, err := rd.pump(ctx, scanCtx, src.info.Size(), readUntilEnd, func() bool { return win.done }, win.add); err != nil {
		return nil, false, err
	}
	if !win.done {
		// Finalising a decoder left mid-stream by an early stop would report
		// an ordinary partial sequence as malformed.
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

// scanAlive separates a caller who gave up from a budget that expired; the two
// are never collapsed.
func scanAlive(ctx, scanCtx context.Context, budget time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scanErr := scanCtx.Err()
	// The caller may have cancelled after the first check. In particular,
	// follow passes the same context for both, and that cancellation must not
	// be reported as an expired scan budget.
	if err := ctx.Err(); err != nil {
		return err
	}
	if scanErr != nil {
		return fmt.Errorf("%w: scan budget of %s expired", errors.ErrLogScanIncomplete, budget)
	}
	return nil
}

type reader struct {
	f     *File
	src   *fileSource
	buf   []byte
	split lineSplitter
}

func newReader(f *File, src *fileSource) *reader {
	return &reader{
		f:     f,
		src:   src,
		buf:   make([]byte, readBufferBytes),
		split: lineSplitter{maxBytes: f.maxBufferBytes},
	}
}

func (r *reader) push(text string, emit func(string) error) error {
	return r.split.push(text, emit)
}

func (r *reader) finish(emit func(string) error) error {
	text, err := r.src.dec.decode(nil, true)
	if err != nil {
		return err
	}
	if err := r.split.push(text, emit); err != nil {
		return err
	}
	return r.split.flush(emit)
}

// pump reads towards end, emitting logical lines. reachedEnd is false only
// when the deadline expired with content still to read, so a caller must not
// treat a yield as an end.
func (r *reader) pump(ctx, scanCtx context.Context, end int64, deadline time.Time, stop func() bool, emit func(string) error) (bool, error) {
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

		want := len(r.buf)
		if end >= 0 {
			if remaining := end - r.src.off; remaining < int64(want) {
				want = int(remaining)
			}
		}
		if want <= 0 {
			return true, nil
		}

		n, err := r.src.fh.Read(r.buf[:want])
		if n > 0 {
			r.src.off += int64(n)
			// The decoder is never finalised here, however close to end.
			text, decErr := r.src.dec.decode(r.buf[:n], false)
			if decErr != nil {
				return false, decErr
			}
			if pushErr := r.push(text, emit); pushErr != nil {
				return false, pushErr
			}
		}
		switch {
		case stderrors.Is(err, io.EOF):
			return true, nil
		case err != nil:
			return false, fmt.Errorf("%w: reading %s: %w", errors.ErrLogSourceNotReadable, trimPath(r.src.path), err)
		case n == 0:
			// The source is shorter than its stat said.
			return true, nil
		}
	}
}

// lineSplitter turns decoded text into complete logical lines, holding any
// unterminated remainder until it is terminated or the generation ends.
type lineSplitter struct {
	partial  strings.Builder
	maxBytes int64
	// full reports that the consumer has everything it will keep, so the only
	// thing left to settle is whether anything follows. remainder records that
	// something does. Both are nil unless a caller sets them, which leaves the
	// followed stream splitting exactly as before.
	full      func() bool
	remainder func()
}

// sated reports a consumer that will keep nothing more and notes that the
// text still in hand is the remainder it was waiting to hear about. Nothing
// of that text is assembled into a line or charged against any budget.
func (s *lineSplitter) sated() bool {
	if s.full == nil || !s.full() {
		return false
	}
	s.remainder()
	return true
}

func (s *lineSplitter) push(text string, emit func(string) error) error {
	for len(text) > 0 {
		if s.sated() {
			return nil
		}
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			s.partial.WriteString(text)
			if s.maxBytes > 0 && int64(s.partial.Len()) > s.maxBytes {
				return fmt.Errorf("%w: one logical line reached %d bytes with no terminator, and the maximum is %d",
					errors.ErrLogBufferExceeded, s.partial.Len(), s.maxBytes)
			}
			return nil
		}
		line := text[:idx]
		if s.partial.Len() > 0 {
			line = s.partial.String() + line
			s.partial.Reset()
		}
		if err := emit(line); err != nil {
			return err
		}
		text = text[idx+1:]
	}
	return nil
}

// flush emits the held remainder as one final logical line. Nothing of it has
// been emitted before, so it can neither be spliced nor duplicated.
func (s *lineSplitter) flush(emit func(string) error) error {
	if s.partial.Len() == 0 {
		return nil
	}
	if s.sated() {
		s.partial.Reset()
		return nil
	}
	line := s.partial.String()
	s.partial.Reset()
	return emit(line)
}

// window selects lines with bounded retention. Nothing is sized from the
// request: tailLines and lineOffset may be enormous, so retention grows by
// appending and is bounded by limits that fail loudly.
type window struct {
	headAnchored bool
	skip, keep   int64
	tail, offset int64
	capBinds     bool
	lines        []string
	skipped      int64
	dropped      bool
	more         bool
	done         bool
	bytes        int64
	maxBytes     int64
	maxLines     int64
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
	// Only the requested window is retained. A line arriving once it is full
	// displaces one, and that displacement is the evidence a shortened window
	// used to need a whole extra retained line to prove.
	w.keep = need
	return w, nil
}

func (w *window) add(line string) error {
	if w.headAnchored {
		if w.skipped < w.skip {
			w.skipped++
			return nil
		}
		if w.full() {
			// Reached only if a line was assembled anyway; the fact that one
			// exists is all this settles.
			w.noteRemainder()
			return nil
		}
		return w.retain(line)
	}
	// Evict before retaining, so the counts reflect the final window size
	// rather than a transient spike holding both the departing and the
	// arriving line.
	for int64(len(w.lines)) >= w.keep {
		w.bytes -= int64(len(w.lines[0])) + 1
		w.lines = w.lines[1:]
		w.dropped = true
	}
	return w.retain(line)
}

// full reports a head page that has everything it will return. Only the head
// page can be full: a tail page keeps sliding to the end of the source.
func (w *window) full() bool {
	return w.headAnchored && w.keep > 0 && int64(len(w.lines)) >= w.keep
}

// noteRemainder records that content exists beyond the page. Just the bit is
// kept, so the scan can stop instead of decoding and assembling lines it has
// already decided to discard.
func (w *window) noteRemainder() {
	if !w.headAnchored {
		return
	}
	w.more = true
	w.done = true
}

func (w *window) retain(line string) error {
	w.bytes += int64(len(line)) + 1
	if w.maxBytes > 0 && w.bytes > w.maxBytes {
		return fmt.Errorf("%w: the retained lines reached %d bytes, and the maximum is %d",
			errors.ErrLogBufferExceeded, w.bytes, w.maxBytes)
	}
	if w.maxLines > 0 && int64(len(w.lines)) >= w.maxLines {
		return fmt.Errorf("%w: the retained lines reached %d, and the maximum is %d",
			errors.ErrLogBufferExceeded, len(w.lines)+1, w.maxLines)
	}
	w.lines = append(w.lines, line)
	return nil
}

func (w *window) window() ([]string, bool) {
	if w.headAnchored {
		return w.lines, w.more
	}
	// Nothing beyond the requested window is held, so a displaced line is the
	// only sign that the cap shortened what the caller asked for.
	return TailWindow(w.lines, w.tail, w.offset), w.capBinds && w.dropped
}

// chunkWriter batches content into chunks and carries the flags that ride with
// it.
type chunkWriter struct {
	sink    Sink
	limit   int
	ceiling int64
	sent    int64
	buf     strings.Builder
	rotated bool
}

func newChunkWriter(sink Sink, limit int, ceiling int64) *chunkWriter {
	if limit < minChunkBytes {
		limit = minChunkBytes
	}
	return &chunkWriter{sink: sink, limit: limit, ceiling: ceiling}
}

func (w *chunkWriter) write(s string) error {
	for len(s) > 0 {
		if w.buf.Len()+len(s) <= w.limit {
			w.buf.WriteString(s)
			return nil
		}
		if w.buf.Len() > 0 {
			// A newline boundary already in the buffer is preferred over
			// splitting the text being added.
			if err := w.emitBuffered(Chunk{}); err != nil {
				return err
			}
			continue
		}
		cut := runeBoundary(s, w.limit)
		w.buf.WriteString(s[:cut])
		s = s[cut:]
		if err := w.emitBuffered(Chunk{}); err != nil {
			return err
		}
	}
	return nil
}

// pendRotated marks that the next chunk carrying content comes from a
// replacement file. It stays pending until there is content, so a rotation
// into a still-empty file is announced when its first content arrives.
func (w *chunkWriter) pendRotated() {
	w.rotated = true
}

func (w *chunkWriter) flush(truncated bool) error {
	if w.buf.Len() == 0 && !truncated {
		return nil
	}
	return w.emitBuffered(Chunk{Truncated: truncated})
}

// marker emits a flag-only chunk. Buffered content goes first, so a marker
// never overtakes content it should follow.
func (w *chunkWriter) marker(flags Chunk) error {
	if w.buf.Len() > 0 {
		if err := w.emitBuffered(Chunk{}); err != nil {
			return err
		}
	}
	return w.sink(flags)
}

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

func runeBoundary(s string, max int) int {
	if len(s) <= max {
		return len(s)
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		cut = max
	}
	return cut
}
