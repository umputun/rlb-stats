package nginx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// collect runs t.Run in a goroutine and returns a function that stops it and returns
// everything received so far. Tailer is started with a small poll interval so tests
// finish in well under the default 500 ms.
func startTailer(t *testing.T, path string, fromStart bool) (ctx context.Context, cancel context.CancelFunc, lines chan Line, wait func()) {
	t.Helper()
	return startTailerAt(t, Tailer{Path: path, FromStart: fromStart})
}

// startTailerAt runs tl with a short poll interval, like startTailer
func startTailerAt(t *testing.T, tl Tailer) (ctx context.Context, cancel context.CancelFunc, lines chan Line, wait func()) {
	t.Helper()
	ctx, cancel = context.WithCancel(context.Background())
	lines = make(chan Line, 64)
	tl.PollInterval = 20 * time.Millisecond
	var wg sync.WaitGroup
	wg.Go(func() {
		tl.Run(ctx, lines)
	})
	wait = wg.Wait
	return ctx, cancel, lines, wait
}

func collectUntil(t *testing.T, lines chan Line, want int, deadline time.Duration) []string {
	t.Helper()
	got := make([]string, 0, want)
	timeout := time.After(deadline)
	for len(got) < want {
		select {
		case line, ok := <-lines:
			if !ok {
				return got
			}
			got = append(got, line.Text)
		case <-timeout:
			return got
		}
	}
	return got
}

func TestTailerReadsFromStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	got := collectUntil(t, lines, 3, time.Second)
	assert.Equal(t, []string{"one", "two", "three"}, got)
}

func TestTailerAppendsAfterOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()

	_, err = f.WriteString("first\nsecond\n")
	require.NoError(t, err)

	got := collectUntil(t, lines, 2, time.Second)
	assert.Equal(t, []string{"first", "second"}, got)
}

func TestTailerHandlesPartialLine(t *testing.T) {
	// Writer flushes an incomplete line, then completes it: the tailer must hold the
	// fragment until the newline arrives, not emit "hal" and "f".
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()

	_, err = f.WriteString("hal")
	require.NoError(t, err)
	// a brief wait so the tailer gets a chance to read the partial fragment
	time.Sleep(80 * time.Millisecond)
	_, err = f.WriteString("f\n")
	require.NoError(t, err)

	got := collectUntil(t, lines, 1, time.Second)
	assert.Equal(t, []string{"half"}, got)
}

func TestCheckRotationDrainsOldFdOnInodeChange(t *testing.T) {
	// Deterministic coverage for the drain-before-reopen fix in checkRotation.
	// The race window the fix closes is between drain's EOF and os.Stat: nginx writes a
	// trailing line to the old inode while rlb-stats is between those two calls. Under
	// Run's ticker-driven loop this gap is hard to force in a timing test; the previous
	// try passed with the fix removed. Here we open the file at package level, do an
	// initial drain, write a late line, rename+create, and call checkRotation directly.
	// Mutation check (verified by hand): remove the `t.drain(ctx, st, out)` call inside
	// checkRotation and this test must fail to see "late-on-old-fd".
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))

	ctx := t.Context()
	tl := &Tailer{Path: path, FromStart: true, PollInterval: time.Hour /* never auto-ticks */}
	st := &tailState{}
	require.NoError(t, tl.open(st))

	out := make(chan Line, 8)

	// 1. baseline drain: reads "one\n" and reaches EOF
	require.True(t, tl.drain(ctx, st, out))
	assert.Equal(t, "one", (<-out).Text)

	// 2. the race window: write a late line to the (still open) old inode, THEN rotate
	oldF, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = oldF.WriteString("late-on-old-fd\n")
	require.NoError(t, err)
	require.NoError(t, oldF.Close())
	require.NoError(t, os.Rename(path, path+".1"))
	require.NoError(t, os.WriteFile(path, []byte("post-rotate\n"), 0o600))

	// 3. checkRotation must detect the inode change, drain the OLD fd (surfacing the
	//    late line), close it, and reopen the new file. We then drain the new file too.
	reopened, cont := tl.checkRotation(ctx, st, 20*time.Millisecond, out)
	assert.True(t, reopened)
	assert.True(t, cont)
	require.True(t, tl.drain(ctx, st, out))

	close(out)
	var got []string
	for line := range out {
		got = append(got, line.Text)
	}
	assert.Equal(t, []string{"late-on-old-fd", "post-rotate"}, got,
		"late write to old inode must drain before reopen; new inode must then stream")
}

func TestTailerHandlesRotation(t *testing.T) {
	// classic logrotate: rename access.log -> access.log.1, create new access.log.
	// The tailer must detect the new inode and read the new file from offset 0.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte("pre-rotate\n"), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	// confirm the pre-rotate line surfaced before rotating
	pre := collectUntil(t, lines, 1, time.Second)
	assert.Equal(t, []string{"pre-rotate"}, pre)

	require.NoError(t, os.Rename(path, path+".1"))
	require.NoError(t, os.WriteFile(path, []byte("post-rotate\n"), 0o600))

	got := collectUntil(t, lines, 1, 2*time.Second)
	assert.Equal(t, []string{"post-rotate"}, got, "lines after rotation must stream from the new inode")
}

func TestTailerHandlesTruncation(t *testing.T) {
	// logrotate copytruncate: ": > access.log" truncates in place, nginx continues
	// appending afterwards. The explicit truncate step is visible to the tailer's
	// polling, triggering reopen; a subsequent appender writes the new content.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte("initial\n"), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	pre := collectUntil(t, lines, 1, time.Second)
	assert.Equal(t, []string{"initial"}, pre)

	// explicit truncate — gives the tailer a chance to see size < offset and reopen
	require.NoError(t, os.Truncate(path, 0))
	time.Sleep(100 * time.Millisecond)

	// nginx-style append after truncation
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("after-trunc\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got := collectUntil(t, lines, 1, 2*time.Second)
	assert.Equal(t, []string{"after-trunc"}, got)
}

func TestTailerSeeksToEndByDefault(t *testing.T) {
	// Production use: start at EOF so a restart doesn't re-ingest already-counted history.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte("history-A\nhistory-B\n"), 0o600))

	_, cancel, lines, wait := startTailer(t, path, false /* fromStart */)
	defer wait()
	defer cancel()

	// nothing should be emitted from the pre-existing content; a short wait proves it
	select {
	case line := <-lines:
		t.Fatalf("tailer emitted pre-existing line %q but should seek to EOF", line.Text)
	case <-time.After(150 * time.Millisecond):
	}

	// a new line after startup must still land
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("fresh\n")
	require.NoError(t, err)

	got := collectUntil(t, lines, 1, time.Second)
	assert.Equal(t, []string{"fresh"}, got)
}

func TestTailerClosesChannelOnCancel(t *testing.T) {
	// Downstream consumer should see the channel close so a `for range` exits cleanly.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))

	ctx, cancel, lines, wait := startTailer(t, path, true)
	_ = ctx
	cancel()

	// drain whatever's buffered, then expect closure within a short deadline
	closed := false
	timeout := time.After(time.Second)
loop:
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				closed = true
				break loop
			}
		case <-timeout:
			break loop
		}
	}
	assert.True(t, closed, "lines channel must close when ctx is cancelled")
	wait()
}

func TestTailerSurvivesOversizedLine(t *testing.T) {
	// regression trap for the critical finding: an oversized line used to permanently
	// poison the carry buffer. revmux reproduced the bug with a scratch tail.go after a
	// 2 MiB line, two normal lines, by `cap() > N` plus `s = s[:0]` (capacity sticks).
	// This test writes an over-cap line sandwiched between normal lines and asserts the
	// tailer drops the oversized one but keeps emitting the normal ones.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	defer f.Close()

	_, err = f.WriteString("before\n")
	require.NoError(t, err)
	// one line well above maxLineBytes (1 MiB) — pathologically long UA, malicious writer
	huge := make([]byte, 2*1024*1024)
	for i := range huge {
		huge[i] = 'x'
	}
	huge = append(huge, '\n')
	_, err = f.Write(huge)
	require.NoError(t, err)
	_, err = f.WriteString("after1\nafter2\n")
	require.NoError(t, err)

	got := collectUntil(t, lines, 3, 3*time.Second)
	assert.Equal(t, []string{"before", "after1", "after2"}, got,
		"oversized line must be dropped but subsequent lines must still emit")
}

func TestTailerSurvivesMissingFileAtStartup(t *testing.T) {
	// Operational case: rlb-stats boots before nginx creates its log. The tailer must
	// retry until the file appears, not crash or exit.
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")

	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()

	// no file yet: nothing emitted
	select {
	case line := <-lines:
		t.Fatalf("tailer emitted %q before the file existed", line.Text)
	case <-time.After(80 * time.Millisecond):
	}

	// now create and populate
	require.NoError(t, os.WriteFile(path, []byte("hello\n"), 0o600))

	got := collectUntil(t, lines, 1, 2*time.Second)
	assert.Equal(t, []string{"hello"}, got)
}

// inodeOf returns the inode of path
func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return fileInode(fi)
}

func TestTailerReportsLineEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(path, []byte("one\ntwo\r\nthree\n"), 0o600))
	_, cancel, lines, wait := startTailer(t, path, true)
	defer wait()
	defer cancel()
	inode, head := inodeOf(t, path), firstLineHash("one\n")
	for _, want := range []Line{{Text: "one", Inode: inode, Head: head, End: 4}, {Text: "two", Inode: inode, Head: head, End: 9},
		{Text: "three", Inode: inode, Head: head, End: 15}} {
		select {
		case got := <-lines:
			assert.Equal(t, want, got)
		case <-time.After(time.Second):
			t.Fatalf("no line %q", want.Text)
		}
	}
}

// firstLineHash is what headOf returns for a file starting with line
func firstLineHash(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:8])
}

// collectLines reads n lines from lines or fails the test after a second
func collectLines(t *testing.T, lines chan Line, n int) []Line {
	t.Helper()
	var got []Line
	for range n {
		select {
		case l := <-lines:
			got = append(got, l)
		case <-time.After(time.Second):
			t.Fatalf("got only %v", got)
		}
	}
	return got
}

// setMtime sets path's modification time to at
func setMtime(t *testing.T, path string, at time.Time) {
	t.Helper()
	require.NoError(t, os.Chtimes(path, at, at))
}

func TestTailerResumes(t *testing.T) {
	saved := time.Now().Add(-time.Hour) // when the earlier run stored its position

	t.Run("same file, at the saved offset", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\nc\n"), 0o600))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: inodeOf(t, path), Offset: 4, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"c"}, collectUntil(t, lines, 1, time.Second))
	})

	t.Run("same file truncated below the offset, from its beginning", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("x\n"), 0o600))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path, Start: &store.TailPosition{Inode: inodeOf(t, path), Offset: 400}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"x"}, collectUntil(t, lines, 1, time.Second))
	})

	t.Run("same file truncated and grown back past the offset, from its beginning", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("aaaa\nbbbb\n"), 0o600))
		inode := inodeOf(t, path)
		// copytruncate or `: > access.log` keeps the inode
		require.NoError(t, os.WriteFile(path, []byte("new1 line\nnew2 line\n"), 0o600))
		require.Equal(t, inode, inodeOf(t, path))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: inode, Offset: 10, Head: firstLineHash("aaaa\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"new1 line", "new2 line"}, collectUntil(t, lines, 2, time.Second))
	})

	t.Run("rotated, rest of the rotated file then the new one", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\nc\n"), 0o600))
		oldInode := inodeOf(t, path)
		require.NoError(t, os.Rename(path, path+".1"))
		require.NoError(t, os.WriteFile(path, []byte("d\n"), 0o600))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: oldInode, Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []Line{{Text: "b", Inode: oldInode, Head: firstLineHash("a\n"), End: 4},
			{Text: "c", Inode: oldInode, Head: firstLineHash("a\n"), End: 6},
			{Text: "d", Inode: inodeOf(t, path), Head: firstLineHash("d\n"), End: 2}}, collectLines(t, lines, 3))
	})

	t.Run("rotated twice, every generation written since the save", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		oldInode := inodeOf(t, path)
		require.NoError(t, os.Rename(path, path+".2")) // rotated twice: X is now .2
		require.NoError(t, os.WriteFile(path+".1", []byte("y1\ny2\n"), 0o600))
		require.NoError(t, os.WriteFile(path, []byte("z1\n"), 0o600))
		require.NoError(t, os.WriteFile(path+".3", []byte("old\n"), 0o600)) // rotated out before the save
		setMtime(t, path+".3", saved.Add(-time.Hour))
		setMtime(t, path+".2", saved.Add(10*time.Minute))
		setMtime(t, path+".1", saved.Add(20*time.Minute))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: oldInode, Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"b", "y1", "y2", "z1"}, collectUntil(t, lines, 4, time.Second))
	})

	t.Run("copied and truncated while stopped, the rest of the copy then the log", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		inode := inodeOf(t, path)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		require.NoError(t, err)
		_, err = f.WriteString("c\nd\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		// logrotate copytruncate: copy to .1, then truncate the log in place and nginx goes on
		content, err := os.ReadFile(path) //nolint:gosec // test file
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path+".1", content, 0o600))
		require.NoError(t, os.WriteFile(path, []byte("e\n"), 0o600))
		require.Equal(t, inode, inodeOf(t, path))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: inode, Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"b", "c", "d", "e"}, collectUntil(t, lines, 4, time.Second))
	})

	t.Run("recovery stopped half way resumes it without skipping the newer generation", func(t *testing.T) {
		// the earlier run read part of .2 and saved its position after .1 was last written
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\nc\n"), 0o600))
		oldInode := inodeOf(t, path)
		require.NoError(t, os.Rename(path, path+".2"))
		require.NoError(t, os.WriteFile(path+".1", []byte("y1\ny2\n"), 0o600))
		require.NoError(t, os.WriteFile(path, []byte("z1\n"), 0o600))
		setMtime(t, path+".2", saved.Add(10*time.Minute))
		setMtime(t, path+".1", saved.Add(20*time.Minute))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: oldInode, Offset: 4, Head: firstLineHash("a\n"), SavedAt: time.Now()}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"c", "y1", "y2", "z1"}, collectUntil(t, lines, 4, time.Second))
	})

	t.Run("the log rotates while recovery reads the rotated file, its content is still read", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		require.NoError(t, os.WriteFile(path+".1", []byte("a\nb\nc\n"), 0o600))
		require.NoError(t, os.WriteFile(path, []byte("c1\nc2\n"), 0o600))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lines := make(chan Line) // unbuffered: the tailer waits on each line
		tl := Tailer{Path: path, PollInterval: 20 * time.Millisecond,
			Start: &store.TailPosition{Inode: inodeOf(t, path+".1"), Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}}
		var wg sync.WaitGroup
		wg.Go(func() { tl.Run(ctx, lines) })
		defer wg.Wait()
		defer cancel()
		first := <-lines
		require.Equal(t, "b", first.Text)
		// logrotate runs now: .1 -> .2, the current log -> .1, a new log
		require.NoError(t, os.Rename(path+".1", path+".2"))
		require.NoError(t, os.Rename(path, path+".1"))
		require.NoError(t, os.WriteFile(path, []byte("d1\n"), 0o600))
		assert.Equal(t, []string{"c", "c1", "c2", "d1"}, collectUntil(t, lines, 4, 2*time.Second))
	})

	t.Run("an empty-file position, then copied and truncated while stopped", func(t *testing.T) {
		// the position was saved while the log was still empty, so it has no first line
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		inode := inodeOf(t, path)
		require.NoError(t, os.WriteFile(path+".1", []byte("a\nb\n"), 0o600))
		require.NoError(t, os.WriteFile(path, []byte("e\n"), 0o600))
		setMtime(t, path+".1", saved.Add(10*time.Minute))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: inode, Offset: 0, SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"a", "b", "e"}, collectUntil(t, lines, 3, time.Second))
	})

	t.Run("rotated file compressed, the uncompressed newer one and the new log", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		oldInode := inodeOf(t, path)
		require.NoError(t, os.Rename(path, filepath.Join(dir, "kept-elsewhere"))) // keeps the inode in use
		require.NoError(t, os.WriteFile(path+".2.gz", []byte("compressed"), 0o600))
		require.NoError(t, os.WriteFile(path+".1", []byte("y1\n"), 0o600))
		require.NoError(t, os.WriteFile(path, []byte("z1\n"), 0o600))
		setMtime(t, path+".2.gz", saved.Add(10*time.Minute))
		setMtime(t, path+".1", saved.Add(20*time.Minute))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: oldInode, Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"y1", "z1"}, collectUntil(t, lines, 2, time.Second))
	})

	t.Run("a rotated file with the saved inode but other content is read whole", func(t *testing.T) {
		// the inode was freed and reused by a later generation, which the first line tells apart
		path := filepath.Join(t.TempDir(), "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		inode := inodeOf(t, path)
		require.NoError(t, os.Rename(path, path+".1"))
		require.NoError(t, os.WriteFile(path, []byte("z1\n"), 0o600))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: inode, Offset: 2, Head: firstLineHash("other\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"a", "b", "z1"}, collectUntil(t, lines, 3, time.Second))
	})

	t.Run("rotated file gone, the new one from its beginning", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "access.log")
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o600))
		oldInode := inodeOf(t, path)
		// moved under a name the tailer does not look at, which keeps its inode from being reused
		require.NoError(t, os.Rename(path, filepath.Join(dir, "archived")))
		require.NoError(t, os.WriteFile(path, []byte("d\n"), 0o600))
		_, cancel, lines, wait := startTailerAt(t, Tailer{Path: path,
			Start: &store.TailPosition{Inode: oldInode, Offset: 2, Head: firstLineHash("a\n"), SavedAt: saved}})
		defer wait()
		defer cancel()
		assert.Equal(t, []string{"d"}, collectUntil(t, lines, 1, time.Second))
	})
}

func TestHeadOf(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct{ content, want string }{
		"empty":            {content: "", want: ""},
		"no complete line": {content: "partial", want: ""},
		"first line":       {content: "one\ntwo\n", want: firstLineHash("one\n")},
		"first line over a KiB": {content: strings.Repeat("x", 1500) + "\n",
			want: firstLineHash(strings.Repeat("x", 1024))},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name)
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			f, err := os.Open(path) //nolint:gosec // test file
			require.NoError(t, err)
			defer f.Close()
			assert.Equal(t, tc.want, headOf(f))
		})
	}
}

func TestEndPosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(path, []byte("one\ntwo\n"), 0o600))
	pos, err := EndPosition(path)
	require.NoError(t, err)
	assert.Equal(t, store.TailPosition{Inode: inodeOf(t, path), Offset: 8, Head: firstLineHash("one\n")}, pos)
	_, err = EndPosition(path + ".missing")
	assert.Error(t, err)
}
