package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBolt_Records(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.bd")
	s, err := NewBolt(dbPath)
	require.NoError(t, err)
	t0 := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	c := NewCandle()
	c.StartMinute = t0
	c.Nodes[AllNode] = Info{Volume: 1}

	_, ok, err := s.LastRecordEnd()
	require.NoError(t, err)
	assert.False(t, ok, "no records yet")

	recs := []Record{
		{End: t0.Add(2 * time.Minute), Listener: "b", File: "/e.mp3", Bytes: 2},
		{End: t0, Listener: "a", File: "/e.mp3", Bytes: 1, Counted: true, App: "Overcast", City: "London",
			LatLon: &[2]float64{51.51, -0.09}},
		{End: t0, Listener: "c", File: "/e.mp3", Bytes: 3}, // the same nanosecond as a
	}
	require.NoError(t, s.SaveBatch(Batch{Candles: []Candle{c}, Records: recs, LogPath: "/var/log/a.log", Pos: TailPosition{Offset: 9}}))
	require.NoError(t, s.Close())

	s, err = NewBolt(dbPath)
	require.NoError(t, err)
	defer s.Close()
	var got []Record
	require.NoError(t, s.Records(context.Background(), t0, t0.Add(time.Hour), func(r Record) error {
		got = append(got, r)
		return nil
	}))
	require.Len(t, got, 3)
	assert.Equal(t, []string{"a", "c", "b"}, []string{got[0].Listener, got[1].Listener, got[2].Listener}, "oldest first")
	assert.True(t, got[0].Counted)
	assert.Equal(t, "Overcast", got[0].App)
	assert.Equal(t, &[2]float64{51.51, -0.09}, got[0].LatLon)
	assert.Nil(t, got[1].LatLon)

	got = nil
	require.NoError(t, s.Records(context.Background(), t0.Add(time.Minute), t0.Add(time.Hour), func(r Record) error {
		got = append(got, r)
		return nil
	}))
	assert.Len(t, got, 1, "from is inclusive, earlier records are left out")

	last, ok, err := s.LastRecordEnd()
	require.NoError(t, err)
	assert.True(t, ok)
	assert.True(t, last.Equal(t0.Add(2*time.Minute)))

	pos, ok, err := s.TailPosition("/var/log/a.log")
	require.NoError(t, err)
	assert.True(t, ok, "the position is saved in the same batch")
	assert.Equal(t, int64(9), pos.Offset)
	loaded, err := s.Load(context.Background(), t0, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.Len(t, loaded, 1)
}

func TestBolt_PruneRecords(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	var recs []Record
	for i := range 25000 {
		recs = append(recs, Record{End: t0.Add(time.Duration(i) * time.Second), Listener: "x", File: "/e.mp3"})
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))

	n, err := s.PruneRecords(t0.Add(20000 * time.Second))
	require.NoError(t, err)
	assert.Equal(t, 20000, n, "deleted in chunks across transactions")
	left := 0
	require.NoError(t, s.Records(context.Background(), t0, t0.Add(48*time.Hour), func(Record) error { left++; return nil }))
	assert.Equal(t, 5000, left)
}

func TestBolt_ListenerKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.bd")
	s, err := NewBolt(dbPath)
	require.NoError(t, err)
	k1, err := s.ListenerKey()
	require.NoError(t, err)
	assert.Len(t, k1, 32)
	require.NoError(t, s.Close())

	s, err = NewBolt(dbPath)
	require.NoError(t, err)
	defer s.Close()
	k2, err := s.ListenerKey()
	require.NoError(t, err)
	assert.Equal(t, k1, k2, "the key survives a restart, so listener ids stay stable")

	other, err := NewBolt(filepath.Join(t.TempDir(), "other.bd"))
	require.NoError(t, err)
	defer other.Close()
	k3, err := other.ListenerKey()
	require.NoError(t, err)
	assert.NotEqual(t, k1, k3, "each store generates its own")
}

func TestBolt_PruneRecordsCutoffBefore1970(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.SaveBatch(Batch{Records: []Record{{End: time.Now(), Listener: "x", File: "/e.mp3"}}}))
	// --records-keep of a century puts the cutoff before 1970
	n, err := s.PruneRecords(time.Now().Add(-100 * 365 * 24 * time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "today's record is not older than 1927")
	_, ok, err := s.LastRecordEnd()
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestBolt_Sessions(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	recs := []Record{
		{End: t0, Listener: "a", File: "/", Duration: 600_000, Timed: true, Stream: true},
		{End: t0.Add(time.Minute), Listener: "b", File: "/e.mp3", Bytes: 1 << 20, Counted: true},
		{End: t0.Add(2 * time.Minute), Listener: "c", File: `/"ls":true.mp3`}, // the marker text in a path is escaped, so it does not match
		{End: t0.Add(3 * time.Minute), Listener: "d", File: "/", Duration: 60_000, Timed: true, Stream: true},
		{End: t0.Add(2 * time.Hour), Listener: "e", File: "/", Stream: true}, // after the range
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))

	var got []string
	require.NoError(t, s.Sessions(context.Background(), t0, t0.Add(time.Hour), func(r Record) error {
		got = append(got, r.Listener)
		return nil
	}))
	assert.Equal(t, []string{"a", "d"}, got, "stream sessions in the range only")
}

func TestBolt_CountedListeners(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	recs := []Record{
		{End: t0, Listener: "a", File: "/e.mp3", Counted: true},
		{End: t0.Add(time.Minute), Listener: "b", File: "/e.mp3"},                                         // not a download
		{End: t0.Add(2 * time.Minute), Listener: "c", File: `/"n":true "l":"x".mp3`},                      // marker texts in a path are escaped
		{End: t0.Add(3 * time.Minute), Listener: "d", File: "/", Stream: true, Timed: true},               // a stream session
		{End: t0.Add(4 * time.Minute), Listener: "e", File: `/x"l":"z.mp3`, Counted: true, App: `"l":"q`}, // listener after look-alikes
		{End: t0.Add(time.Hour), Listener: "f", File: "/e.mp3", Counted: true},                            // at the end bound
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))

	var got []string
	require.NoError(t, s.CountedListeners(context.Background(), t0.Add(time.Hour), func(l []byte, end time.Time) error {
		got = append(got, string(l)+"@"+end.UTC().Format("15:04"))
		return nil
	}))
	assert.Equal(t, []string{"a@20:00", "e@20:04"}, got, "counted downloads before the bound, oldest first")
}

func TestBolt_FileDownloads(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	recs := []Record{
		{End: t0, Listener: "a", File: "/rt_podcast931.mp3", Host: "cdn.radio-t.com", Counted: true},
		{End: t0.Add(time.Minute), Listener: "b", File: "/radio-t/media/rt_podcast931.mp3", Host: "archive.rucast.net", Counted: true},
		{End: t0.Add(2 * time.Minute), Listener: "c", File: "/rt_podcast931.mp3"},                 // not a download
		{End: t0.Add(3 * time.Minute), Listener: "d", File: "/rt_podcast9310.mp3", Counted: true}, // the name is only a prefix
		{End: t0.Add(4 * time.Minute), Listener: "e", File: "/x/rt_podcast931.mp3.part", Counted: true},
		{End: t0.Add(5 * time.Minute), Listener: "f", File: "/rt_podcast931.mp3/other.mp3", Counted: true}, // in a directory name
		{End: t0.Add(400 * 24 * time.Hour), Listener: "g", File: "/rt_podcast931.mp3", Counted: true},
		{End: t0.Add(6 * time.Minute), Listener: "h", File: "/a&b.mp3", Counted: true}, // encoded as a&b
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))

	files := func(name string) []string {
		var got []string
		require.NoError(t, s.FileDownloads(context.Background(), name, func(r Record) error {
			got = append(got, r.Listener)
			return nil
		}))
		return got
	}
	assert.Equal(t, []string{"a", "b", "g"}, files("rt_podcast931.mp3"), "every path and host, all of history")
	assert.Equal(t, []string{"h"}, files("a&b.mp3"), "a name the encoding escapes")
	assert.Empty(t, files("missing.mp3"))
}

func TestBolt_CountedPlaces(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	ll := &[2]float64{52.52, -13.4}
	recs := []Record{
		{End: t0.Add(-time.Second), Listener: "a", File: "/e.mp3", Counted: true, Country: "DE", City: "Before"}, // before from
		{End: t0, Listener: "b", File: "/e.mp3", Counted: true, Country: "DE", City: "Berlin", LatLon: ll},
		{End: t0.Add(time.Minute), Listener: "c", File: "/e.mp3", Country: "DE", City: "Uncounted"},
		{End: t0.Add(2 * time.Minute), Listener: "d", File: "/e.mp3", Counted: true, Country: "DE"}, // no city
		{End: t0.Add(3 * time.Minute), Listener: "e", File: `/"ci":"Fake","c":"ZZ".mp3`, Counted: true, Country: "NL", City: "Amsterdam"},
		{End: t0.Add(4 * time.Minute), Listener: "f", File: `/"n":true.mp3`, Country: "NL", City: "NotCounted"}, // marker in a path
		{End: t0.Add(5 * time.Minute), Listener: "g", File: "/e.mp3", Counted: true, Country: "US", City: `Coeur d"Alene <x>`},
		{End: t0.Add(6 * time.Minute), Listener: "h", File: "/e.mp3", Counted: true, City: "Nowhere"},        // no country
		{End: t0.Add(time.Hour), Listener: "i", File: "/e.mp3", Counted: true, Country: "DE", City: "After"}, // at the end bound
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))

	var got []Place
	require.NoError(t, s.CountedPlaces(context.Background(), t0, t0.Add(time.Hour), func(p Place) error {
		got = append(got, p)
		return nil
	}))
	assert.Equal(t, []Place{
		{Country: "DE", City: "Berlin", LatLon: ll},
		{Country: "NL", City: "Amsterdam"},
		{Country: "US", City: `Coeur d"Alene <x>`},
	}, got, "counted downloads with a city and a country in [from, to), oldest first")
}

func TestBolt_RecordsPage(t *testing.T) {
	s, err := NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	recs := []Record{
		{End: t0.Add(-time.Second), Listener: "before"},
		{End: t0, Listener: "a"},
		{End: t0, Listener: "b"}, // the same nanosecond as a: the cursor keeps them apart
		{End: t0, Listener: "c"},
		{End: t0.Add(time.Minute), Listener: "d"},
		{End: t0.Add(time.Hour), Listener: "at-to"},
	}
	require.NoError(t, s.SaveBatch(Batch{Records: recs}))
	listeners := func(rs []Record) []string {
		var res []string
		for _, r := range rs {
			res = append(res, r.Listener)
		}
		return res
	}
	ctx := context.Background()

	page, next, err := s.RecordsPage(ctx, t0, t0.Add(time.Hour), nil, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, listeners(page))
	require.NotNil(t, next)
	page, next, err = s.RecordsPage(ctx, t0, t0.Add(time.Hour), next, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"c", "d"}, listeners(page), "the next page starts after the cursor, within one nanosecond too")
	assert.Nil(t, next, "nothing more before to")

	page, next, err = s.RecordsPage(ctx, t0, t0.Add(time.Hour), nil, 4)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "d"}, listeners(page))
	assert.Nil(t, next, "a page that takes the last record has no cursor")

	page, _, err = s.RecordsPage(ctx, t0.Add(time.Minute), t0.Add(2*time.Hour), recordKey(t0, 0), 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"d", "at-to"}, listeners(page), "a cursor before from starts at from")

	_, _, err = s.RecordsPage(ctx, t0, t0.Add(time.Hour), nil, 0)
	require.Error(t, err)

	far := time.Date(2600, 1, 1, 0, 0, 0, 0, time.UTC) // past what a key holds, where it would wrap round to 2015
	page, _, err = s.RecordsPage(ctx, t0, far, nil, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "d", "at-to"}, listeners(page), "a later to reads to the end")
	page, _, err = s.RecordsPage(ctx, far, far.Add(24*time.Hour), nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page, "a from past what a key holds finds nothing")
}
