package nginx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/rlb-stats/app/store"
)

// Tailer streams new lines from a growing file (nginx access log). It handles rotation
// (inode change, same path) and truncation (file shrinks) by reopening transparently.
// Polling-based so the implementation stays dependency-free across platforms; the poll
// interval is tight enough for operational log following and loose enough to idle.
type Tailer struct {
	Path         string              // file to follow
	FromStart    bool                // read from offset 0 on first open when Start is nil; default seeks to EOF
	Start        *store.TailPosition // where an earlier run stopped; overrides FromStart on first open
	PollInterval time.Duration       // default 500 ms

	pending *os.File // the log opened during recovery, which the first open continues with
}

// Line is one line of the log and where it ends, so a reader can record how far it got
type Line struct {
	Text  string
	Inode uint64 // inode of the file the line was read from
	Head  string // hash of that file's first line, see store.TailPosition
	End   int64  // byte offset just past the line's newline in that file
}

const (
	defaultPollInterval = 500 * time.Millisecond
	// maxLineBytes caps a single logical line so a pathological UA header or malicious
	// writer cannot force unbounded growth. Realistic nginx access-log lines run ~1-2 KB.
	maxLineBytes = 1 << 20 // 1 MiB
)

// tailState holds the per-open file state the poll loop mutates. It lives here instead
// of as free variables inside Run so Run can delegate to small methods and stay below
// cyclomatic complexity 30.
type tailState struct {
	file             *os.File
	reader           *bufio.Reader
	inode            uint64
	head             string // hash of the file's first line, empty until it has one
	offset           int64  // bytes of the file consumed so far, the end of the last chunk read
	partial          []byte
	skipUntilNewline bool // dropping chunks of an over-length line until its newline arrives
}

// Run follows the file until ctx is done. Every full line (newline-terminated) is sent
// on out exactly once; a partial trailing fragment is held until the newline arrives.
// Run closes out on return so a downstream `for line := range out` exits cleanly without
// the caller having to arrange a separate done signal.
//
// With Start set, Run continues where an earlier run stopped. When the file at Path is
// still the one Start names, with the same first line, reading resumes at Start.Offset.
// Otherwise the log was rotated or truncated in between: Run looks for the content Start
// names among the rotated files next to Path whose names begin with Path's (access.log.1,
// access.log.2 for access.log) by its first line, which finds a renamed file as well as a
// copytruncate copy, reads it from Start.Offset, then every rotated file modified after it,
// oldest first, then the current file from its beginning. Compressed rotated files are not
// read.
func (t Tailer) Run(ctx context.Context, out chan<- Line) {
	defer close(out)

	interval := t.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}

	if t.Start != nil && !t.recoverRotated(ctx, out) {
		if t.pending != nil {
			_ = t.pending.Close()
		}
		return
	}

	st := &tailState{}
	// first open may fail (file absent at startup); retry on the poll loop until ctx done.
	if err := t.open(st); err != nil {
		if !waitOrClosed(ctx, interval) {
			return
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if st.file != nil {
			if !t.drain(ctx, st, out) {
				return
			}
		}
		if st.file == nil {
			if err := t.open(st); err != nil {
				if !waitOrClosed(ctx, interval) {
					return
				}
				continue
			}
		} else if reopened, cont := t.checkRotation(ctx, st, interval, out); cont {
			if !reopened {
				return
			}
			continue
		}

		select {
		case <-ctx.Done():
			if st.file != nil {
				_ = st.file.Close()
			}
			return
		case <-ticker.C:
		}
	}
}

// open seeks to the right offset and resets per-file state so a reopen starts clean.
// After the first open any subsequent reopen reads from offset 0, so FromStart is
// flipped on so later opens stream the whole post-rotation file.
func (t *Tailer) open(st *tailState) error {
	if st.file != nil {
		_ = st.file.Close()
	}
	nf := t.pending
	t.pending = nil
	if nf == nil {
		var err error
		if nf, err = os.Open(t.Path); err != nil {
			return err
		}
	}
	fi, err := nf.Stat()
	if err != nil {
		_ = nf.Close()
		return err
	}
	head := headOf(nf)
	var offset int64
	switch {
	case t.Start != nil && fileInode(fi) == t.Start.Inode && fi.Size() >= t.Start.Offset &&
		(t.Start.Head == "" || t.Start.Head == head):
		offset = t.Start.Offset
	case t.Start != nil:
		// truncated below the saved offset, or replaced: everything in it is unread
		offset = 0
	case !t.FromStart:
		offset = fi.Size()
	}
	if _, err := nf.Seek(offset, io.SeekStart); err != nil {
		_ = nf.Close()
		return err
	}
	t.Start = nil
	st.inode = fileInode(fi)
	st.head = head
	st.offset = offset
	st.file = nf
	st.reader = bufio.NewReader(nf)
	// release the buffer rather than slicing to zero: append grows capacity and never
	// shrinks it, so slicing-to-zero after an oversized line would keep the giant backing
	// array and silently fail the maxLineBytes check for everything after.
	st.partial = nil
	st.skipUntilNewline = false
	t.FromStart = true
	return nil
}

// recoverRotated handles a Start whose content is no longer at Path. It finds that content
// next to Path by its first line, whether the file was renamed (access.log.1) or copied
// before Path was truncated (copytruncate), reads it from Start.Offset, then reads whole every
// rotated file changed after it, oldest first. The next open then reads Path from its
// beginning. When it cannot tell (Path or its directory unreadable) it keeps Start for open to
// resume with. Returns false if ctx was cancelled mid-send.
func (t *Tailer) recoverRotated(ctx context.Context, out chan<- Line) bool {
	// the current log is opened before anything else, so a rotation while the rotated files
	// are read cannot swap it for a newer one under its name; open continues with this handle
	active, err := os.Open(t.Path)
	switch {
	case err == nil:
		fi, serr := active.Stat()
		// a position with no first line was saved before a complete line, with nothing read;
		// it cannot tell a copytruncate apart, so the rotated files changed since are read
		if serr == nil && fileInode(fi) == t.Start.Inode && fi.Size() >= t.Start.Offset &&
			t.Start.Head != "" && t.Start.Head == headOf(active) {
			t.pending = active
			return true // the same content, open resumes in place
		}
	case !errors.Is(err, fs.ErrNotExist):
		log.Printf("[WARN] can't open %s, resuming when it can be opened: %v", t.Path, err)
		return true
	default:
		active = nil
	}
	var activeInode uint64
	var activeSize int64
	if active != nil {
		if fi, err := active.Stat(); err == nil {
			activeInode, activeSize = fileInode(fi), fi.Size()
		}
	}
	gens, compressed, err := listRotated(t.Path)
	if err != nil {
		if active != nil {
			_ = active.Close()
		}
		log.Printf("[WARN] can't list rotated logs of %s, resuming when it can be opened: %v", t.Path, err)
		return true
	}
	t.pending = active
	defer func() {
		for _, g := range gens {
			_ = g.file.Close()
		}
	}()
	start := *t.Start
	t.Start, t.FromStart = nil, true

	saved := findSaved(gens, start)
	since := start.SavedAt
	switch {
	case saved >= 0:
		since = gens[saved].mtime
	case start.Head != "":
		log.Printf("[WARN] %s was rotated since the last run and the rotated file was not found, "+
			"lines written to it after offset %d are not counted", t.Path, start.Offset)
	}
	for _, c := range compressed {
		if c.mtime.After(since) {
			log.Printf("[WARN] rotated log %s is compressed, lines in it written since the last run are not counted", c.path)
		}
	}
	for i, g := range gens {
		offset := int64(0)
		switch {
		case activeInode != 0 && g.inode == activeInode:
			continue // the current log, renamed since it was opened; open reads it whole
		case i == saved:
			offset = start.Offset
		case !g.mtime.After(since):
			continue // rotated out before the saved content, already counted
		}
		if !t.readRotated(ctx, g, offset, out) {
			return false
		}
	}
	if active != nil {
		if fi, err := active.Stat(); err == nil && fi.Size() < activeSize {
			log.Printf("[WARN] %s was truncated while the rotated logs were read, the lines copied out of it "+
				"then are not counted", t.Path)
		}
	}
	return true
}

// findSaved returns the index of the rotated file holding the content pos names: the same
// first line and long enough, the same inode first; -1 when there is none
func findSaved(gens []rotatedFile, pos store.TailPosition) int {
	saved := -1
	for i, g := range gens {
		if g.size < pos.Offset || (pos.Head == "" && g.inode != pos.Inode) || (pos.Head != "" && g.head != pos.Head) {
			continue
		}
		if saved < 0 || g.inode == pos.Inode {
			saved = i
		}
	}
	return saved
}

// rotatedFile is an open rotated generation of the log
type rotatedFile struct {
	file  *os.File
	path  string
	inode uint64
	head  string
	size  int64
	mtime time.Time
}

// listRotated opens the uncompressed files next to path whose names begin with its base
// name, oldest first, and lists the compressed ones by name and modification time. Opening them all up front means
// a rotation while they are read does not swap one file for another under a name.
func listRotated(path string) (gens, compressed []rotatedFile, err error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), base) || e.Name() == base {
			continue
		}
		switch filepath.Ext(e.Name()) {
		case ".gz", ".bz2", ".xz", ".zst", ".zip", ".lz4":
			if fi, err := e.Info(); err == nil {
				compressed = append(compressed, rotatedFile{path: e.Name(), mtime: fi.ModTime()})
			}
			continue
		}
		if !e.Type().IsRegular() {
			continue // a FIFO would block the open, a directory or link is not a rotated log
		}
		g := rotatedFile{path: filepath.Join(dir, e.Name())}
		f, err := os.Open(g.path) //nolint:gosec // a sibling of the configured log path
		if err != nil {
			log.Printf("[WARN] can't open rotated log %s, lines in it are not counted: %v", g.path, err)
			continue
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			_ = f.Close()
			continue
		}
		g.file, g.inode, g.head, g.size, g.mtime = f, fileInode(fi), headOf(f), fi.Size(), fi.ModTime()
		gens = append(gens, g)
	}
	sort.Slice(gens, func(i, j int) bool { return gens[i].mtime.Before(gens[j].mtime) })
	return gens, compressed, nil
}

// readRotated sends the lines of an open rotated file from offset to its end
func (t *Tailer) readRotated(ctx context.Context, g rotatedFile, offset int64, out chan<- Line) bool {
	if _, err := g.file.Seek(offset, io.SeekStart); err != nil {
		log.Printf("[WARN] can't seek rotated log %s to %d: %v", g.path, offset, err)
		return true
	}
	log.Printf("[INFO] reading rotated log %s from offset %d", g.path, offset)
	st := &tailState{file: g.file, reader: bufio.NewReader(g.file), inode: g.inode, head: g.head, offset: offset}
	return t.drain(ctx, st, out)
}

// headOf identifies a file's content by a hash of its first line, or of its first KiB when
// that holds no newline. It returns "" while the file has neither, since a shorter prefix
// would still change as the file grows. Appending never changes it, so it tells whether a
// file with a known inode still holds the same content or was truncated and written anew.
func headOf(f *os.File) string {
	buf := make([]byte, 1024)
	n, _ := f.ReadAt(buf, 0)
	end := bytes.IndexByte(buf[:n], '\n') + 1
	if end == 0 {
		if n < len(buf) {
			return ""
		}
		end = n
	}
	sum := sha256.Sum256(buf[:end])
	return hex.EncodeToString(sum[:8])
}

// EndPosition returns the position at the current end of the file at path, where a tailer
// starting at the end begins reading
func EndPosition(path string) (store.TailPosition, error) {
	f, err := os.Open(path) //nolint:gosec // the configured log path
	if err != nil {
		return store.TailPosition{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return store.TailPosition{}, err
	}
	return store.TailPosition{Inode: fileInode(fi), Offset: fi.Size(), Head: headOf(f)}, nil
}

// drain reads all currently available lines; returns false if ctx cancelled mid-send.
func (t *Tailer) drain(ctx context.Context, st *tailState, out chan<- Line) bool {
	for {
		chunk, err := st.reader.ReadBytes('\n')
		st.offset += int64(len(chunk))
		if len(chunk) > 0 {
			if !appendAndMaybeEmit(ctx, st, chunk, out) {
				_ = st.file.Close()
				return false
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		// a read error: close and let the poll loop reopen
		_ = st.file.Close()
		st.file = nil
		return true
	}
}

// appendAndMaybeEmit extends st.partial with chunk; on newline it emits a full line.
// On overflow (one logical line exceeds maxLineBytes) it enters a "skip until newline"
// state, drops every byte of the overlong line including this chunk, and resumes normal
// emission from the first line after it. Returns false only on ctx cancellation during
// the send.
//
// The length-based check and the full slice release matter: capacity grows and never
// shrinks via append, so `cap(st.partial) > N` plus `st.partial = st.partial[:0]`
// permanently poisons the tailer after one oversized line — every subsequent append
// still exceeds N and gets discarded. Using len() plus nil-ing the slice resets both.
func appendAndMaybeEmit(ctx context.Context, st *tailState, chunk []byte, out chan<- Line) bool {
	// skip state: the current logical line already overflowed; drain chunks until we
	// see the terminating newline, then drop both the state and the carry buffer.
	if st.skipUntilNewline {
		if chunk[len(chunk)-1] == '\n' {
			st.skipUntilNewline = false
			st.partial = nil
		}
		return true
	}

	// pre-check: if adding this chunk would push the carry buffer past the cap, enter
	// skip state. If the chunk already carries its own newline, settle the state inline.
	if len(st.partial)+len(chunk) > maxLineBytes {
		if chunk[len(chunk)-1] == '\n' {
			st.partial = nil
			return true
		}
		st.skipUntilNewline = true
		st.partial = nil
		return true
	}

	st.partial = append(st.partial, chunk...)
	if chunk[len(chunk)-1] != '\n' {
		return true
	}
	line := string(st.partial[:len(st.partial)-1])
	// trim trailing CR for files written on Windows-like hosts
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	st.partial = st.partial[:0]
	if st.head == "" && st.file != nil {
		st.head = headOf(st.file) // the file had no complete first line when it was opened
	}
	return sendLine(ctx, out, Line{Text: line, Inode: st.inode, Head: st.head, End: st.offset})
}

// checkRotation stats the path and reopens on inode change or truncation.
// Returns (reopened, cont): cont=true means skip the ticker wait; reopened=false means
// a reopen failed and the ctx was cancelled during the retry delay.
//
// On inode change we drain the old fd one final time before open() closes it: any lines
// nginx wrote between drain's EOF and this stat land on the old inode and would otherwise
// be lost. The grace drain closes that millisecond-wide window; a bigger "keep the old fd
// open across a few polls" grace covers the window where nginx hasn't yet reopened after
// logrotate's rename+create but is left for a follow-up — the typical loss there is a
// handful of lines on daily rotations.
func (t *Tailer) checkRotation(ctx context.Context, st *tailState, interval time.Duration, out chan<- Line) (reopened, cont bool) {
	fi, err := os.Stat(t.Path)
	if err != nil {
		// path disappeared; keep current fd draining until a newer open succeeds
		return true, false
	}
	if fileInode(fi) == st.inode && fi.Size() >= currentOffset(st.file) {
		return true, false
	}
	// rotation (inode changed) or truncation (size < offset): drain the old fd for any
	// trailing lines nginx wrote between the drain-at-the-top and this stat, then reopen
	// from the start of the new file. The out channel is the same one Run drains to.
	if st.file != nil && !t.drain(ctx, st, out) {
		return false, true
	}
	t.FromStart = true
	if err := t.open(st); err != nil {
		if !waitOrClosed(ctx, interval) {
			return false, true
		}
	}
	return true, true
}

// waitOrClosed sleeps for d or returns false if ctx is done first.
func waitOrClosed(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// sendLine delivers a line on out, respecting ctx cancellation so a stuck consumer
// cannot pin the tailer. Returns false if ctx is done.
func sendLine(ctx context.Context, out chan<- Line, line Line) bool {
	select {
	case out <- line:
		return true
	case <-ctx.Done():
		return false
	}
}

// fileInode returns the inode number from a FileInfo (Linux + Darwin). On platforms
// that don't expose a *syscall.Stat_t it falls back to 0, disabling rotation detection
// by inode (the size-shrink path still catches truncation).
func fileInode(fi os.FileInfo) uint64 {
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(sys.Ino) //nolint:gosec,unconvert // Darwin returns uint64, Linux returns uint64 on amd64; the convert keeps 32-bit arches happy
	}
	return 0
}

// currentOffset reports where the next read will come from; used to detect truncation
// (file shrank below our reader position). Errors treated as "unknown, pretend offset 0"
// so a transient Seek failure doesn't trigger a spurious reopen loop.
func currentOffset(f *os.File) int64 {
	off, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0
	}
	return off
}
