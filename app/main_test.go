package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/nginx"
	"github.com/umputun/rlb-stats/app/store"
)

func TestNewTailer(t *testing.T) {
	newStore := func(t *testing.T) *store.Bolt {
		t.Helper()
		s, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	logPath := filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(logPath, []byte("one\ntwo\n"), 0o600))

	t.Run("first start at the end stores that position at once", func(t *testing.T) {
		s := newStore(t)
		tl, key := newTailer(s, logPath, false)
		assert.Equal(t, logPath, key, "keyed by the absolute path")
		require.NotNil(t, tl.Start)
		assert.Equal(t, int64(8), tl.Start.Offset)
		pos, ok, err := s.TailPosition(key)
		require.NoError(t, err)
		require.True(t, ok, "stored before any line is read, so a crash does not skip what is written next")
		assert.Equal(t, int64(8), pos.Offset)
		assert.Equal(t, tl.Start.Inode, pos.Inode)
	})

	t.Run("first start from the beginning stores that position at once", func(t *testing.T) {
		s := newStore(t)
		tl, key := newTailer(s, logPath, true)
		require.NotNil(t, tl.Start)
		assert.Equal(t, int64(0), tl.Start.Offset)
		pos, ok, err := s.TailPosition(key)
		require.NoError(t, err)
		require.True(t, ok, "a rotation before the first save can then still find this file")
		assert.Equal(t, int64(0), pos.Offset)
		assert.Equal(t, tl.Start.Inode, pos.Inode)
		assert.NotEmpty(t, pos.Head)
	})

	t.Run("a stored position wins over the flag", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.SaveMany(nil, logPath, store.TailPosition{Inode: 9, Offset: 4}))
		tl, _ := newTailer(s, logPath, true)
		require.NotNil(t, tl.Start)
		assert.Equal(t, store.TailPosition{Inode: 9, Offset: 4}, store.TailPosition{Inode: tl.Start.Inode, Offset: tl.Start.Offset})
	})

	t.Run("an unreadable log is read from its end once it can be, as asked", func(t *testing.T) {
		locked := filepath.Join(t.TempDir(), "locked.log")
		require.NoError(t, os.WriteFile(locked, []byte("old\n"), 0o000))
		if f, err := os.Open(locked); err == nil { //nolint:gosec // test file
			_ = f.Close()
			t.Skip("running as a user who can read any file")
		}
		s := newStore(t)
		tl, _ := newTailer(s, locked, false)
		assert.Nil(t, tl.Start)
		assert.False(t, tl.FromStart, "only a log that does not exist yet is all new")
	})

	t.Run("a missing log is read from its beginning once it appears", func(t *testing.T) {
		s := newStore(t)
		tl, key := newTailer(s, filepath.Join(t.TempDir(), "absent.log"), false)
		assert.Nil(t, tl.Start)
		assert.True(t, tl.FromStart, "everything in a log created after the start is new")
		_, ok, err := s.TailPosition(key)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

// TestNewTailerFirstStartIgnoresOldRotations runs the tailer main sets up on a first start,
// with an empty log and an older rotated one next to it, as right after a rotation: only
// lines written from now on are read
func TestNewTailerFirstStartIgnoresOldRotations(t *testing.T) {
	for _, fromStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("from start %v", fromStart), func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "access.log")
			require.NoError(t, os.WriteFile(logPath, nil, 0o600))
			require.NoError(t, os.WriteFile(logPath+".1", []byte("counted by an earlier version\n"), 0o600))
			s, err := store.NewBolt(filepath.Join(dir, "stats.bd"))
			require.NoError(t, err)
			defer s.Close()
			tl, _ := newTailer(s, logPath, fromStart)
			tl.PollInterval = 10 * time.Millisecond

			ctx, cancel := context.WithCancel(context.Background())
			lines := make(chan nginx.Line, 8)
			done := make(chan struct{})
			go func() { tl.Run(ctx, lines); close(done) }()
			time.Sleep(50 * time.Millisecond)
			f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // test file
			require.NoError(t, err)
			_, err = f.WriteString("new\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			select {
			case l := <-lines:
				assert.Equal(t, "new", l.Text)
			case <-time.After(time.Second):
				t.Fatal("no line")
			}
			cancel()
			<-done
		})
	}
}

func TestListenerID(t *testing.T) {
	id := listenerID([]byte("key one"))
	a := id("1.2.3.4", "Overcast/3.0")
	assert.Len(t, a, 16)
	assert.Equal(t, a, id("1.2.3.4", "Overcast/3.0"), "stable")
	assert.NotEqual(t, a, id("1.2.3.4", "AntennaPod/3.5"), "another app on the same IP is another listener")
	assert.NotEqual(t, a, id("1.2.3.5", "Overcast/3.0"))
	assert.NotEqual(t, a, listenerID([]byte("key two"))("1.2.3.4", "Overcast/3.0"), "depends on the key")
	assert.NotContains(t, a, "1.2.3.4")
	assert.NotEqual(t, id("1.2.3.4", "5Overcast"), id("1.2.3.45", "Overcast"), "the separator keeps IP and agent apart")
}

func TestPruneRecordsKeepsAtLeastTwoDays(t *testing.T) {
	s, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	now := time.Now()
	require.NoError(t, s.SaveBatch(store.Batch{Records: []store.Record{
		{End: now.Add(-72 * time.Hour), Listener: "old", File: "/e.mp3"},
		{End: now.Add(-30 * time.Hour), Listener: "within two days", File: "/e.mp3"},
		{End: now, Listener: "current", File: "/e.mp3"},
	}}))
	pruneRecords(s, recordsRetention(time.Hour), true)
	var left []string
	require.NoError(t, s.Records(context.Background(), now.Add(-100*time.Hour), now.Add(time.Minute), func(r store.Record) error {
		left = append(left, r.Listener)
		return nil
	}))
	assert.Equal(t, []string{"within two days", "current"}, left, "an hour is raised to two days, so a 30-hour-old record stays")
}

func TestPruneRecordsSparesTheNewestTwoDays(t *testing.T) {
	// after an outage of a week, the newest records are older than the retention by wall clock
	s, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	now := time.Now()
	require.NoError(t, s.SaveBatch(store.Batch{Records: []store.Record{
		{End: now.Add(-10 * 24 * time.Hour), Listener: "old", File: "/e.mp3"},
		{End: now.Add(-7*24*time.Hour - 36*time.Hour), Listener: "a day and a half before", File: "/e.mp3"},
		{End: now.Add(-7 * 24 * time.Hour), Listener: "newest", File: "/e.mp3"},
	}}))
	pruneRecords(s, 48*time.Hour, true)
	var left []string
	require.NoError(t, s.Records(context.Background(), now.Add(-30*24*time.Hour), now, func(r store.Record) error {
		left = append(left, r.Listener)
		return nil
	}))
	assert.Equal(t, []string{"a day and a half before", "newest"}, left, "the two days before the newest record stay for the restore")

	pruneRecords(s, 48*time.Hour, false)
	left = nil
	require.NoError(t, s.Records(context.Background(), now.Add(-30*24*time.Hour), now, func(r store.Record) error {
		left = append(left, r.Listener)
		return nil
	}))
	assert.Empty(t, left, "with nginx tailing off nothing is restored, so retention follows the clock")
}

func TestNewConsumerCloudflare(t *testing.T) {
	s, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	filter, err := nginx.NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	for _, cf := range []bool{false, true} {
		c, err := newConsumer(s, filter, "", 1, cf, nil)
		require.NoError(t, err)
		assert.Equal(t, cf, c.Cloudflare)
	}
}

func TestOpenGeoIP(t *testing.T) {
	locate, credit, err := openGeoIP("")
	require.NoError(t, err)
	assert.Nil(t, locate, "no database, no lookup")
	assert.Empty(t, credit)

	locate, credit, err = openGeoIP("geo/testdata/test.mmdb")
	require.NoError(t, err)
	require.NotNil(t, locate)
	assert.Equal(t, geo.Location{Country: "GB", City: "London", LatLon: &[2]float64{51.51, -0.09}}, locate("192.0.2.17"))
	assert.Equal(t, "https://www.maxmind.com", credit.URL, "the dashboard credits the database's vendor")

	_, _, err = openGeoIP(filepath.Join(t.TempDir(), "missing.mmdb"))
	require.Error(t, err, "a database that does not open stops the start")

	s, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	filter, err := nginx.NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	c, err := newConsumer(s, filter, "", 1, false, locate)
	require.NoError(t, err)
	require.NotNil(t, c.Locate, "the consumer looks clients up")
}
