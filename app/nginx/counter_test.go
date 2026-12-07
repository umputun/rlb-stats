package nginx

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

func TestCounter(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	rec := func(listener, file string, at time.Duration, bytes int64, rng string) store.Record {
		return store.Record{End: t0.Add(at), Listener: listener, File: file, Bytes: bytes, Range: rng}
	}
	mib := int64(1 << 20)
	tests := []struct {
		name    string
		records []store.Record
		want    []bool
	}{
		{name: "one full download", records: []store.Record{rec("a", "/e.mp3", 0, 90*mib, "")}, want: []bool{true}},
		{name: "range requests add up, counted when they reach the threshold",
			records: []store.Record{rec("a", "/e.mp3", 0, mib/2, "bytes=0-"), rec("a", "/e.mp3", time.Minute, mib/2, "bytes=524288-"),
				rec("a", "/e.mp3", 10*time.Minute, 30*mib, "bytes=1048576-")},
			want: []bool{false, true, false}},
		{name: "below the threshold all day is no download",
			records: []store.Record{rec("a", "/e.mp3", 0, 100_000, ""), rec("a", "/e.mp3", 23*time.Hour, 100_000, "")},
			want:    []bool{false, false}},
		{name: "a probe does not start the window",
			records: []store.Record{rec("a", "/e.mp3", 0, 2, "bytes=0-1"), rec("a", "/e.mp3", 23*time.Hour+30*time.Minute, mib, ""),
				rec("a", "/e.mp3", 24*time.Hour+time.Minute, mib, "")},
			want: []bool{false, true, false}},
		{name: "the same listener the next day counts again",
			records: []store.Record{rec("a", "/e.mp3", 0, mib, ""), rec("a", "/e.mp3", 23*time.Hour, mib, ""),
				rec("a", "/e.mp3", 24*time.Hour, mib, "")},
			want: []bool{true, false, true}},
		{name: "another listener or another file is another download",
			records: []store.Record{rec("a", "/e.mp3", 0, mib, ""), rec("b", "/e.mp3", time.Minute, mib, ""),
				rec("a", "/f.mp3", 2*time.Minute, mib, "")},
			want: []bool{true, true, true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Counter{}
			got := make([]bool, len(tc.records))
			for i, r := range tc.records {
				got[i] = c.Count(&r)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCounterSweepsOldWindows(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	c := &Counter{MinBytes: 1}
	for i := range 100 {
		c.Count(&store.Record{End: t0, Listener: string(rune('a' + i%26)), File: "/e.mp3", Bytes: 1})
	}
	require.NotEmpty(t, c.windows)
	c.Count(&store.Record{End: t0.Add(25 * time.Hour), Listener: "z", File: "/f.mp3", Bytes: 1})
	assert.Len(t, c.windows, 1, "only the new window is left a day later")
}

// recordList serves records from a slice, as the store does
type recordList []store.Record

func (l recordList) LastRecordEnd() (time.Time, bool, error) {
	if len(l) == 0 {
		return time.Time{}, false, nil
	}
	return l[len(l)-1].End, true, nil
}

func (l recordList) Records(_ context.Context, from, to time.Time, fn func(store.Record) error) error {
	for _, r := range l {
		if !r.End.Before(from) && r.End.Before(to) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestRestoreCounter(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	stored := recordList{
		{End: t0, Listener: "old", File: "/e.mp3", Bytes: 1 << 20, Counted: true},                  // more than a day before the newest
		{End: t0.Add(2 * time.Hour), Listener: "a", File: "/e.mp3", Bytes: 1 << 20, Counted: true}, // a counted download
		{End: t0.Add(3 * time.Hour), Listener: "b", File: "/e.mp3", Bytes: 600_000},                // half way there
		{End: t0.Add(26 * time.Hour), Listener: "c", File: "/f.mp3", Bytes: 10},
	}
	c := &Counter{}
	n, err := RestoreCounter(context.Background(), stored, c)
	require.NoError(t, err)
	assert.Equal(t, 3, n, "the records of the day before the newest one")

	at := t0.Add(25*time.Hour + 30*time.Minute)
	assert.False(t, c.Count(&store.Record{End: at, Listener: "a", File: "/e.mp3", Bytes: 1 << 20}),
		"a's window from 2 hours past t0 is still open and counted")
	assert.True(t, c.Count(&store.Record{End: at, Listener: "b", File: "/e.mp3", Bytes: 500_000}),
		"b's restored bytes and these reach the threshold")
	assert.True(t, c.Count(&store.Record{End: at, Listener: "old", File: "/e.mp3", Bytes: 1 << 20}),
		"old's window was not restored, it is past")

	n, err = RestoreCounter(context.Background(), recordList{}, &Counter{})
	require.NoError(t, err)
	assert.Zero(t, n)
}

// TestRestoreMatchesUninterrupted counts a listener's requests once straight through and once
// with a restart before the last ones, restoring the windows from the stored records as main
// does, and expects the same downloads
func TestRestoreMatchesUninterrupted(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	mib := int64(1 << 20)
	type req struct {
		listener string
		at       time.Duration
		bytes    int64
	}
	tests := []struct {
		name    string
		reqs    []req
		restart int // requests before the restart
	}{
		{name: "sessions spread over more than a day",
			reqs:    []req{{"a", 0, 2 * mib}, {"a", 2 * time.Hour, 2 * mib}, {"a", 25 * time.Hour, 2 * mib}, {"a", 27 * time.Hour, 2 * mib}},
			restart: 3},
		{name: "the window expired, the newest record is someone else's",
			reqs:    []req{{"a", 0, 2 * mib}, {"a", 2 * time.Hour, 2 * mib}, {"b", 25 * time.Hour, 2 * mib}, {"a", 25*time.Hour + 30*time.Minute, 300_000}},
			restart: 3},
		{name: "a counted download anchors the window, not the replay start",
			reqs:    []req{{"a", 0, 90 * mib}, {"a", 23 * time.Hour, 90 * mib}, {"a", 25 * time.Hour, 90 * mib}, {"a", 47 * time.Hour, 90 * mib}},
			restart: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			records := make([]store.Record, len(tc.reqs))
			for i, r := range tc.reqs {
				records[i] = store.Record{End: t0.Add(r.at), Listener: r.listener, File: "/e.mp3", Bytes: r.bytes}
			}
			straight := &Counter{}
			want := 0
			for _, r := range records {
				if straight.Count(&r) {
					want++
				}
			}

			first := &Counter{}
			got := 0
			stored := make(recordList, 0, tc.restart)
			for _, r := range records[:tc.restart] {
				r.Counted = first.Count(&r)
				if r.Counted {
					got++
				}
				stored = append(stored, r)
			}
			restarted := &Counter{}
			_, err := RestoreCounter(context.Background(), stored, restarted)
			require.NoError(t, err)
			for _, r := range records[tc.restart:] {
				if restarted.Count(&r) {
					got++
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestRestoreKeepsFractionalSeconds(t *testing.T) {
	// a log with sub-second times: the continuation's age must rebuild the window's real start
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 100_000_000, time.UTC)
	first := store.Record{End: t0, Listener: "a", File: "/e.mp3", Bytes: 1 << 20}
	next := store.Record{End: t0.Add(5*time.Second + 800*time.Millisecond + 500*time.Microsecond), Listener: "a", File: "/e.mp3",
		Bytes: 1 << 20} // a remainder below the stored millisecond
	c := &Counter{}
	first.Counted = c.Count(&first)
	next.Counted = c.Count(&next)
	require.True(t, first.Counted)

	restored := &Counter{}
	_, err := RestoreCounter(context.Background(), recordList{first, next}, restored)
	require.NoError(t, err)
	assert.False(t, restored.Count(&store.Record{End: t0.Add(time.Hour), Listener: "a", File: "/e.mp3", Bytes: 1 << 20}),
		"the restored window is the counted one")
}

func TestCounterRestoreSkipsStream(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	c := &Counter{}
	c.Restore(store.Record{End: t0, Listener: "a", File: "/", Bytes: 50 << 20, Stream: true})
	assert.False(t, c.Count(&store.Record{End: t0.Add(time.Hour), Listener: "a", File: "/", Bytes: 500_000}),
		"a listening session opens no counting window, so half a megabyte does not reach the threshold")
}
