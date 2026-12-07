package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestSaveAndLoadLogEntryBolt(t *testing.T) {
	// normal flow
	file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
	assert.Nil(t, err, "created temp file")

	s, err := NewBolt(file.Name())
	assert.Nil(t, err, "engine created")

	testCandle := NewCandle()
	testCandle.StartMinute = time.Unix(0, 0)

	assert.Nil(t, s.Save(testCandle), "saved fine")
	savedCandle, err := s.Load(context.Background(), time.Unix(0, 0), time.Unix(0, 0).Add(time.Hour))
	assert.Nil(t, err, "key found")
	require.NotEqual(t, []Candle{}, savedCandle, "key found")
	savedCandle[0].StartMinute = savedCandle[0].StartMinute.Local() // a machine running in UTC decodes the time in time.UTC
	assert.EqualValues(t, testCandle, savedCandle[0], "matches loaded msg")

	assert.Nil(t, os.Remove(file.Name()), "removed fine")

	// broken DB file
	badBolt, err := NewBolt("/dev/null")
	assert.Nil(t, badBolt, "nil returned on error")
	assert.NotNil(t, err, "engine not created")
}

func TestBolt_SaveMergesSameMinute(t *testing.T) {
	file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	defer os.Remove(file.Name())

	s, err := NewBolt(file.Name())
	require.NoError(t, err)
	defer s.Close()

	minute := time.Unix(0, 0)

	first := Candle{
		StartMinute: minute,
		Nodes: map[string]Info{
			"n1":  {Volume: 2, Files: map[string]int{"a.mp3": 2}},
			"all": {Volume: 2, Files: map[string]int{"a.mp3": 2}, Apps: map[string]int{"Overcast": 2}},
		},
	}
	second := Candle{
		StartMinute: minute,
		Nodes: map[string]Info{
			"n1":  {Volume: 1, Files: map[string]int{"a.mp3": 1}},
			"n2":  {Volume: 3, Files: map[string]int{"b.mp3": 3}},
			"all": {Volume: 4, Files: map[string]int{"a.mp3": 1, "b.mp3": 3}, Apps: map[string]int{"Overcast": 1, UnknownApp: 3}},
		},
	}

	require.NoError(t, s.Save(first))
	require.NoError(t, s.Save(second), "second write for the same minute must merge, not overwrite")

	loaded, err := s.Load(context.Background(), minute, minute.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, loaded, 1, "same minute stays a single candle")

	got := loaded[0]
	assert.Equal(t, 3, got.Nodes["n1"].Volume, "n1 volume summed across both writes")
	assert.Equal(t, 3, got.Nodes["n1"].Files["a.mp3"])
	assert.Equal(t, 3, got.Nodes["n2"].Volume, "node only in second write is kept")
	assert.Equal(t, 6, got.Nodes["all"].Volume, "all volume summed")
	assert.Equal(t, 3, got.Nodes["all"].Files["a.mp3"])
	assert.Equal(t, 3, got.Nodes["all"].Files["b.mp3"])
	assert.Equal(t, map[string]int{"Overcast": 3, UnknownApp: 3}, got.Nodes["all"].Apps, "app counts summed")

	later := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
	third := Candle{StartMinute: later, Nodes: map[string]Info{"all": {Volume: 1, Files: map[string]int{"a.mp3": 1}}}}
	fourth := Candle{StartMinute: later, Nodes: map[string]Info{"all": {Volume: 1, Apps: map[string]int{"Overcast": 1}}}}
	require.NoError(t, s.Save(third))
	require.NoError(t, s.Save(fourth))
	loaded, err = s.Load(context.Background(), later, later.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, map[string]int{"Overcast": 1}, loaded[0].Nodes["all"].Apps, "apps kept through a merge with a candle stored without them")
}

func TestBolt_SaveOverwritesCorruptEntry(t *testing.T) {
	file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	defer os.Remove(file.Name())

	s, err := NewBolt(file.Name())
	require.NoError(t, err)
	defer s.Close()

	minute := time.Unix(0, 0)
	key := fmt.Appendf(nil, "%d", minute.Unix())

	// plant a corrupt (non-JSON) value at the key
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).Put(key, []byte("not json"))
	}))

	candle := Candle{StartMinute: minute, Nodes: map[string]Info{
		"all": {Volume: 5, Files: map[string]int{"a.mp3": 5}},
	}}
	// save must overwrite the unreadable entry rather than fail
	require.NoError(t, s.Save(candle))

	loaded, err := s.Load(context.Background(), minute, minute.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, 5, loaded[0].Nodes["all"].Volume, "corrupt entry overwritten with the new candle")
}

func TestBolt_LoadSkipsCorruptEntry(t *testing.T) {
	file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	defer os.Remove(file.Name())

	s, err := NewBolt(file.Name())
	require.NoError(t, err)
	defer s.Close()

	good := Candle{StartMinute: time.Unix(60, 0), Nodes: map[string]Info{
		AllNode: {Volume: 7, Files: map[string]int{"a.mp3": 7}},
	}}
	require.NoError(t, s.Save(good))

	// plant a corrupt value at a neighbouring minute inside the same range
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).Put(fmt.Appendf(nil, "%d", int64(120)), []byte("not json"))
	}))

	loaded, err := s.Load(context.Background(), time.Unix(0, 0), time.Unix(600, 0))
	require.NoError(t, err, "unreadable entry must not fail the whole range read")
	require.Len(t, loaded, 1, "corrupt candle skipped, readable one returned")
	assert.Equal(t, 7, loaded[0].Nodes[AllNode].Volume)
}

func TestBolt_TimeRange(t *testing.T) {
	t.Run("non-empty DB returns correct oldest and newest", func(t *testing.T) {
		file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
		require.NoError(t, err)
		defer os.Remove(file.Name())

		s, err := NewBolt(file.Name())
		require.NoError(t, err)
		defer s.Close()

		t1 := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2024, 6, 20, 14, 30, 0, 0, time.UTC)
		t3 := time.Date(2024, 3, 10, 8, 0, 0, 0, time.UTC)

		for _, ts := range []time.Time{t1, t2, t3} {
			c := NewCandle()
			c.StartMinute = ts
			require.NoError(t, s.Save(c))
		}

		oldest, newest, err := s.TimeRange(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, t1.Unix(), oldest.Unix(), "oldest should be earliest saved candle")
		assert.Equal(t, t2.Unix(), newest.Unix(), "newest should be latest saved candle")
	})

	t.Run("empty DB returns zero times", func(t *testing.T) {
		file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
		require.NoError(t, err)
		defer os.Remove(file.Name())

		s, err := NewBolt(file.Name())
		require.NoError(t, err)
		defer s.Close()

		oldest, newest, err := s.TimeRange(context.Background())
		assert.NoError(t, err)
		assert.True(t, oldest.IsZero(), "oldest should be zero for empty DB")
		assert.True(t, newest.IsZero(), "newest should be zero for empty DB")
	})

	t.Run("single entry returns same oldest and newest", func(t *testing.T) {
		file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
		require.NoError(t, err)
		defer os.Remove(file.Name())

		s, err := NewBolt(file.Name())
		require.NoError(t, err)
		defer s.Close()

		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		c := NewCandle()
		c.StartMinute = ts
		require.NoError(t, s.Save(c))

		oldest, newest, err := s.TimeRange(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, ts.Unix(), oldest.Unix())
		assert.Equal(t, ts.Unix(), newest.Unix())
	})
}

func TestBolt_Close(t *testing.T) {
	file, err := os.CreateTemp("/tmp/", "bolt_test.bd.")
	require.NoError(t, err)
	defer os.Remove(file.Name())

	s, err := NewBolt(file.Name())
	require.NoError(t, err)
	assert.NoError(t, s.Close())
}

func TestBolt_SaveMany(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()

	m0 := time.Date(2026, 4, 26, 21, 0, 0, 0, time.UTC)
	candle := func(m int, volume int) Candle {
		c := NewCandle()
		c.StartMinute = m0.Add(time.Duration(m) * time.Minute)
		c.Nodes[AllNode] = Info{Volume: volume, Files: map[string]int{"/a.mp3": volume}, Countries: map[string]int{}}
		return c
	}

	require.NoError(t, s.Save(candle(0, 1)), "a candle already stored for minute 0")
	require.NoError(t, s.SaveMany(nil, "", TailPosition{}), "an empty batch is a no-op")
	// minute 0 merges with the stored candle, and minute 1 appears twice in the batch, as when
	// a minute is split by a shutdown flush; both writes add up
	require.NoError(t, s.SaveMany([]Candle{candle(0, 2), candle(1, 3), candle(1, 4), candle(2, 5)}, "", TailPosition{}))

	got, err := s.Load(context.Background(), m0, m0.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, got, 3)
	for i, want := range []int{3, 7, 5} {
		assert.Equal(t, want, got[i].Nodes[AllNode].Volume, "minute %d volume", i)
		assert.Equal(t, want, got[i].Nodes[AllNode].Files["/a.mp3"], "minute %d file count", i)
	}
}

func TestBolt_TailPosition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.bd")
	s, err := NewBolt(dbPath)
	require.NoError(t, err)

	_, ok, err := s.TailPosition("/var/log/nginx/access.log")
	require.NoError(t, err)
	assert.False(t, ok, "no position before the first save")

	c := NewCandle()
	c.StartMinute = time.Date(2026, 4, 26, 21, 0, 0, 0, time.UTC)
	c.Nodes[AllNode] = Info{Volume: 1}
	require.NoError(t, s.SaveMany([]Candle{c}, "/var/log/nginx/access.log", TailPosition{Inode: 42, Offset: 1000}))
	require.NoError(t, s.SaveMany(nil, "/var/log/nginx/access.log", TailPosition{Inode: 42, Offset: 1500}),
		"a position alone is saved too")
	require.NoError(t, s.SaveMany([]Candle{c}, "", TailPosition{Inode: 1, Offset: 1}), "no path, no position")
	require.NoError(t, s.Close())

	// reopened, as after a restart
	s, err = NewBolt(dbPath)
	require.NoError(t, err)
	defer s.Close()
	pos, ok, err := s.TailPosition("/var/log/nginx/access.log")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, uint64(42), pos.Inode)
	assert.Equal(t, int64(1500), pos.Offset)
	assert.WithinDuration(t, time.Now(), pos.SavedAt, time.Minute, "the save time is recorded")
	_, ok, err = s.TailPosition("/var/log/nginx/other.log")
	require.NoError(t, err)
	assert.False(t, ok, "positions are kept per log path")
}
