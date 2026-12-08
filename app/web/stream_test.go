package web

import (
	"context"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// sessionList is a SessionSource over records in memory
type sessionList []store.Record

func (l sessionList) Sessions(_ context.Context, from, to time.Time, fn func(store.Record) error) error {
	for _, r := range l {
		if !r.End.Before(from) && r.End.Before(to) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestComputeStream(t *testing.T) {
	sat := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
	rec := func(listener string, start time.Time, minutes int) store.Record {
		return store.Record{End: start.Add(time.Duration(minutes) * time.Minute), Duration: int64(minutes) * 60_000, Timed: true,
			Listener: listener, Stream: true}
	}
	src := sessionList{
		// a week earlier: one listener, an hour
		rec("a", sat.Add(-7*24*time.Hour), 60),
		// the latest broadcast: a and b overlap from 20:10 to 20:30, c joins after a 20-minute lull
		rec("a", sat, 30),
		rec("b", sat.Add(10*time.Minute), 60),
		rec("a", sat.Add(30*time.Minute), 10),                  // a reconnects as their first session ends
		rec("c", sat.Add(90*time.Minute), 30),                  // 20 minutes after b left: same broadcast
		{End: sat.Add(time.Hour), Listener: "d", Stream: true}, // no request time: left out
		rec("e", sat.Add(-200*24*time.Hour), 30),               // older than the lookback
	}
	data, err := computeStream(context.Background(), src, sat.Add(3*time.Hour), 0, time.UTC)
	require.NoError(t, err)

	assert.Equal(t, 1, data.Untimed)
	require.Len(t, data.Broadcasts, 2, "the one-week gap splits broadcasts, the 20-minute lull does not")
	latest := data.Broadcasts[0]
	assert.Equal(t, sat.Format(time.RFC3339), latest.Start)
	assert.Equal(t, sat.Add(120*time.Minute).Format(time.RFC3339), latest.End)
	assert.Equal(t, 2, latest.Peak, "a and b overlap; a's second session starts as the first ends")
	assert.Equal(t, 3, latest.Listeners)
	assert.Equal(t, 33, latest.AvgMinutes, "(30+60+10+30)/4 minutes")
	assert.Equal(t, 1, data.Broadcasts[1].Peak)

	var opt struct {
		Series []struct {
			Data [][]int64 `json:"data"`
		} `json:"series"`
	}
	require.NoError(t, json.Unmarshal([]byte(data.ChartJSON), &opt))
	points := opt.Series[0].Data
	require.Len(t, points, 121, "a point per minute from 20:00 to 22:00")
	at := func(minute int) int64 {
		require.Equal(t, sat.Add(time.Duration(minute)*time.Minute).UnixMilli(), points[minute][0])
		return points[minute][1]
	}
	assert.Equal(t, int64(1), at(5), "a alone")
	assert.Equal(t, int64(2), at(15), "a and b")
	assert.Equal(t, int64(2), at(30), "a's first session ended at 20:30, their second starts then, b is on")
	assert.Equal(t, int64(2), at(29), "a's first session and b")
	assert.Equal(t, int64(0), at(80), "the lull")
	assert.Equal(t, int64(1), at(100), "c")
}

func TestComputeStreamEmpty(t *testing.T) {
	data, err := computeStream(context.Background(), sessionList{}, time.Now(), 0, time.UTC)
	require.NoError(t, err)
	assert.Empty(t, data.Broadcasts)
	assert.Empty(t, data.ChartJSON)
}

func TestServerDashboardStream(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	end := time.Now().Add(-time.Hour).Truncate(time.Minute)
	sessions := sessionList{{End: end, Duration: 3_600_000, Timed: true, Listener: "a", Stream: true}}
	page := func(t *testing.T, src SessionSource) string {
		t.Helper()
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, Sessions: src}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=24h") //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return string(b)
	}
	body := page(t, sessions)
	assert.Contains(t, body, "<h2>Live Stream</h2>")
	assert.Contains(t, body, `id="stream-data"`)
	assert.Contains(t, body, "<td>60 min</td>", "the session's length")
	assert.NotContains(t, page(t, nil), "Live Stream", "no stream configured, no section")
}

func TestComputeStreamEdges(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
	at := func(listener string, start time.Time, d time.Duration) store.Record {
		return store.Record{End: start.Add(d), Duration: d.Milliseconds(), Timed: true, Listener: listener, Stream: true}
	}
	chart := func(t *testing.T, js template.JS) (data [][]int64, showSymbol bool) {
		t.Helper()
		var opt struct {
			Series []struct {
				Data       [][]int64 `json:"data"`
				ShowSymbol bool      `json:"showSymbol"`
			} `json:"series"`
		}
		require.NoError(t, json.Unmarshal([]byte(js), &opt))
		return opt.Series[0].Data, opt.Series[0].ShowSymbol
	}
	show := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)

	t.Run("a reconnect within a minute is one listener in that minute", func(t *testing.T) {
		src := sessionList{at("a", show, 5*time.Minute+10*time.Second), at("a", show.Add(5*time.Minute+12*time.Second), 10*time.Minute)}
		data, err := computeStream(context.Background(), src, now, 0, time.UTC)
		require.NoError(t, err)
		points, _ := chart(t, data.ChartJSON)
		for _, p := range points {
			assert.LessOrEqual(t, p[1], int64(1), "minute %d", p[0])
		}
		assert.Equal(t, 1, data.Broadcasts[0].Peak)
	})

	t.Run("zero-length sessions are not listening", func(t *testing.T) {
		data, err := computeStream(context.Background(), sessionList{at("a", show, 0)}, now, 0, time.UTC)
		require.NoError(t, err)
		assert.Empty(t, data.Broadcasts)
	})

	t.Run("a broadcast within one minute shows its point", func(t *testing.T) {
		data, err := computeStream(context.Background(), sessionList{at("a", show, 20*time.Second)}, now, 0, time.UTC)
		require.NoError(t, err)
		points, showSymbol := chart(t, data.ChartJSON)
		require.Len(t, points, 1)
		assert.True(t, showSymbol)
	})

	t.Run("a broadcast cut by the start of the lookback is left out", func(t *testing.T) {
		from := now.Add(-streamLookback)
		src := sessionList{
			at("b", from.Add(-time.Hour), 50*time.Minute), // ended before from: not read
			at("c", from.Add(-time.Hour), 2*time.Hour),    // ended after from, started before it
			at("d", show, time.Hour),                      // the latest broadcast
		}
		data, err := computeStream(context.Background(), src, now, 0, time.UTC)
		require.NoError(t, err)
		require.Len(t, data.Broadcasts, 1, "the cut broadcast is dropped instead of shown with a later start")
		assert.Equal(t, show.Format(time.RFC3339), data.Broadcasts[0].Start)
	})

	t.Run("one listener on two overlapping connections is one at the peak", func(t *testing.T) {
		src := sessionList{at("a", show, 10*time.Minute), at("a", show.Add(9*time.Minute), 20*time.Minute)}
		data, err := computeStream(context.Background(), src, now, 0, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, 1, data.Broadcasts[0].Peak)
		assert.Equal(t, 1, data.Broadcasts[0].Listeners)
	})

	t.Run("a broadcast cut by record retention shorter than the lookback is left out", func(t *testing.T) {
		keep := 30 * 24 * time.Hour
		cut := now.Add(-keep)
		src := sessionList{
			at("c", cut.Add(-time.Hour), 2*time.Hour), // its companion that ended before the cutoff was pruned
			at("d", show, time.Hour),
		}
		data, err := computeStream(context.Background(), src, now, keep, time.UTC)
		require.NoError(t, err)
		require.Len(t, data.Broadcasts, 1)
		assert.Equal(t, show.Format(time.RFC3339), data.Broadcasts[0].Start)

		data, err = computeStream(context.Background(), src, now, 0, time.UTC)
		require.NoError(t, err)
		assert.Len(t, data.Broadcasts, 2, "kept for ever, the same broadcast is far from the lookback edge")
	})

	t.Run("sessions without request time only still show the section with a note", func(t *testing.T) {
		engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
		require.NoError(t, err)
		src := sessionList{{End: now.Add(-time.Hour), Listener: "a", Stream: true}}
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, Sessions: src,
			now: func() time.Time { return now }}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=24h") //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		body := string(b)
		assert.Contains(t, body, "<h2>Live Stream</h2>")
		assert.Contains(t, body, "1 sessions were logged without the request time")
		assert.NotContains(t, body, `id="stream-chart"`, "nothing to chart")
	})
}
