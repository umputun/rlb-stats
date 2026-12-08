package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/store"
)

// releaseStub is a ReleaseSource over a fixed set of feed items
type releaseStub map[string]feed.Episode

func (r releaseStub) Episode(name string) (feed.Episode, bool) {
	ep, ok := r[name]
	return ep, ok
}

func (r releaseStub) Releases(from, to time.Time) []feed.Episode {
	var res []feed.Episode
	for _, ep := range r {
		if !ep.Published.IsZero() && !ep.Published.Before(from) && !ep.Published.After(to) {
			res = append(res, ep)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Published.Before(res[j].Published) })
	return res
}

func TestBuildEpisodeChartRelease(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	daily := map[time.Time]int{dayStart(2026, 12, 4, ny): 1, dayStart(2026, 12, 6, ny): 2}
	chart := func(released time.Time) echartsEpisodeOption {
		var opt echartsEpisodeOption
		require.NoError(t, json.Unmarshal([]byte(buildEpisodeChart(daily, released)), &opt))
		return opt
	}

	// 03:00 UTC on 6 December is 22:00 on 5 December in New York, the chart's zone
	opt := chart(time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC))
	require.NotNil(t, opt.Series[0].MarkLine)
	assert.Equal(t, []echartsMarkPoint{{Name: "released", XAxis: "5 Dec 2026"}}, opt.Series[0].MarkLine.Data,
		"the release day is the server's calendar day")
	assert.True(t, opt.Series[0].MarkLine.Label.Show)
	assert.Nil(t, opt.Series[1].MarkLine, "one line, on the bars")

	assert.Nil(t, chart(time.Time{}).Series[0].MarkLine, "no release time")
	assert.Nil(t, chart(time.Date(2026, 12, 3, 12, 0, 0, 0, ny)).Series[0].MarkLine,
		"a release before the first download is off the axis")
	assert.Nil(t, chart(time.Date(2026, 12, 7, 12, 0, 0, 0, ny)).Series[0].MarkLine,
		"a release after the last download is off the axis")
	got := chart(time.Date(2026, 12, 6, 23, 59, 0, 0, ny)).Series[0].MarkLine
	require.NotNil(t, got)
	assert.Equal(t, "6 Dec 2026", got.Data[0].XAxis, "the last day can hold the release")
}

func TestBuildChartDataReleases(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	candles := []store.Candle{
		{StartMinute: t0, Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}},
		{StartMinute: t0.Add(2 * time.Hour), Nodes: map[string]store.Info{store.AllNode: {Volume: 2}}},
	}
	chart := func(releases []feed.Episode) echartsBarOption {
		js, _ := buildChartData(context.Background(), candles, time.Hour, store.AllNode, time.Time{}, time.Time{}, time.UTC, releases)
		var opt echartsBarOption
		require.NoError(t, json.Unmarshal([]byte(js), &opt))
		return opt
	}

	assert.Nil(t, chart(nil).Series[0].MarkLine, "no releases, no lines")

	opt := chart([]feed.Episode{
		{File: "ep1.mp3", Title: "Episode <1>", Published: t0.Add(37 * time.Minute)},
		{File: "ep2.mp3", Published: t0.Add(2*time.Hour + 5*time.Minute)},
	})
	ml := opt.Series[0].MarkLine
	require.NotNil(t, ml)
	require.Len(t, ml.Data, 2)
	assert.Equal(t, "Episode <1>", ml.Data[0].Name)
	assert.InDelta(t, float64(t0.UnixMilli()), ml.Data[0].XAxis, 0, "a line at the start of the bar the release falls in")
	assert.Equal(t, "ep2.mp3", ml.Data[1].Name, "the file names a release without a title")
	assert.InDelta(t, float64(t0.Add(2*time.Hour).UnixMilli()), ml.Data[1].XAxis, 0)
	assert.True(t, ml.Label.Show, "few lines are labelled")
	assert.Equal(t, "dashed", ml.LineStyle.Type)

	many := make([]feed.Episode, maxLabelledReleases+1)
	for i := range many {
		many[i] = feed.Episode{File: fmt.Sprintf("ep%d.mp3", i), Published: t0.Add(time.Duration(i) * time.Hour)}
	}
	ml = chart(many).Series[0].MarkLine
	require.NotNil(t, ml)
	assert.False(t, ml.Label.Show, "many lines show their labels on hover only")
	assert.True(t, ml.Emphasis.Label.Show)
	assert.True(t, chart(many[:maxLabelledReleases]).Series[0].MarkLine.Label.Show)

	ml = chart([]feed.Episode{
		{File: "a.mp3", Title: "A", Published: t0.Add(5 * time.Minute)},
		{File: "b.mp3", Published: t0.Add(50 * time.Minute)},
		{File: "c.mp3", Title: "C", Published: t0.Add(2 * time.Hour)},
	}).Series[0].MarkLine
	require.NotNil(t, ml)
	assert.Equal(t, []echartsMarkPoint{{Name: "A, b.mp3", XAxis: float64(t0.UnixMilli())}, {Name: "C", XAxis: float64(t0.Add(2 * time.Hour).UnixMilli())}},
		ml.Data, "releases of one bar share a line")

	js, _ := buildChartData(context.Background(), candles, time.Hour, store.AllNode, time.Time{}, time.Time{}, time.UTC,
		[]feed.Episode{{File: "x.mp3", Title: "</script><script>alert(1)</script>", Published: t0}})
	assert.NotContains(t, string(js), "</script>", "a title cannot close the script element holding the option")
}

func TestServerReleases(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	first := now.Add(-48 * time.Hour)
	require.NoError(t, engine.SaveBatch(store.Batch{Candles: []store.Candle{
		{StartMinute: first, Nodes: map[string]store.Info{store.AllNode: {Volume: 2,
			Files: map[string]int{"/rt_podcast931.mp3": 1, "/rt_podcast930.mp3": 1, "/undated.mp3": 0, "/other.mp3": 0}}}},
		{StartMinute: now.Add(-time.Hour), Nodes: map[string]store.Info{store.AllNode: {Volume: 2,
			Files: map[string]int{"/undated.mp3": 1, "/other.mp3": 1}}}},
	}}))
	releases := releaseStub{
		"rt_podcast931.mp3": {File: "rt_podcast931.mp3", Title: "Episode <931>", Published: first.Add(-30 * time.Minute)},
		"rt_podcast930.mp3": {File: "rt_podcast930.mp3", Title: "Old one", Published: now.Add(-30 * 24 * time.Hour)},
		"undated.mp3":       {File: "undated.mp3", Title: "Undated"},
		"recent.mp3":        {File: "recent.mp3", Title: "Within the day", Published: now.Add(-3 * time.Hour)},
	}
	get := func(t *testing.T, srv *Server, target string) string {
		t.Helper()
		ts := httptest.NewServer(srv.routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + target) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode, string(b))
		return string(b)
	}
	srv := &Server{Engine: engine, Aggregator: &store.Aggregator{}, Releases: releases, now: func() time.Time { return now }}

	body := get(t, srv, "/episode?file=rt_podcast931.mp3")
	assert.Contains(t, body, "<hgroup><h1>Episode &lt;931&gt;</h1><p>rt_podcast931.mp3</p></hgroup>", "the title, escaped, over the file")
	assert.Contains(t, body, `<time datetime="2026-12-05T11:30:00Z">`, "the release time")
	assert.Contains(t, body, "<small>released</small>")

	body = get(t, srv, "/episode?file=undated.mp3")
	assert.Contains(t, body, "<h1>Undated</h1>")
	assert.NotContains(t, body, "<small>released</small>", "an item without a date has no release tile")

	body = get(t, srv, "/episode?file=other.mp3")
	assert.Contains(t, body, "<h1>other.mp3</h1>", "a file the feed does not list keeps its name")
	assert.NotContains(t, body, "released")

	body = get(t, &Server{Engine: engine, Aggregator: &store.Aggregator{}, now: func() time.Time { return now }},
		"/episode?file=rt_podcast931.mp3")
	assert.Contains(t, body, "<h1>rt_podcast931.mp3</h1>", "no feed, no title")
	assert.NotContains(t, body, "released")

	// the dashboard marks the releases within its period only
	body = get(t, srv, "/?period=24h")
	assert.Contains(t, body, `"markLine"`)
	assert.Contains(t, body, `"name":"Within the day"`)
	assert.NotContains(t, body, "Episode \\u003c931\\u003e", "released before the period")
	body = get(t, srv, "/?period=90d")
	assert.Contains(t, body, `"name":"Episode \u003c931\u003e"`, "titles are JSON-escaped")
	assert.Contains(t, body, `"name":"Old one"`)
	assert.NotContains(t, body, `"name":"Undated"`, "no date, no line")
	body = get(t, &Server{Engine: engine, Aggregator: &store.Aggregator{}, now: func() time.Time { return now }}, "/?period=90d")
	assert.NotContains(t, body, `"markLine"`, "no feed, no lines")
}

func TestBuildChartDataReleaseClockChange(t *testing.T) {
	chatham, err := time.LoadLocation("Pacific/Chatham")
	require.NoError(t, err)
	// Chatham's clocks go back from 03:45 +13:45 to 02:45 +12:45 on 5 April 2026, so 02:55 after
	// the change is a later instant than 03:35 before it, and its candle stays in the 03:00 bar
	before := time.Date(2026, 4, 4, 13, 50, 0, 0, time.UTC) // 03:35 +13:45
	after := time.Date(2026, 4, 4, 14, 10, 0, 0, time.UTC)  // 02:55 +12:45
	candles := []store.Candle{
		{StartMinute: before, Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}},
		{StartMinute: after, Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}},
	}
	js, rows := buildChartData(context.Background(), candles, time.Hour, store.AllNode, time.Time{}, time.Time{}, chatham,
		[]feed.Episode{{File: "ep.mp3", Published: after}})
	require.Len(t, rows, 1, "both candles in one bar")
	var opt echartsBarOption
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	require.NotNil(t, opt.Series[0].MarkLine)
	bar, ok := opt.Series[0].Data[0].([]any)
	require.True(t, ok)
	assert.Equal(t, bar[0], opt.Series[0].MarkLine.Data[0].XAxis, "the release marks the bar holding a download from the same moment")
}

func TestBuildChartDataReleaseAxis(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	candles := []store.Candle{
		{StartMinute: t0, Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}},
		{StartMinute: t0.Add(15 * time.Minute), Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}},
	}
	axis := func(releases []feed.Episode) echartsAxis {
		js, _ := buildChartData(context.Background(), candles, 15*time.Minute, store.AllNode, time.Time{}, time.Time{}, time.UTC, releases)
		var opt echartsBarOption
		require.NoError(t, json.Unmarshal([]byte(js), &opt))
		return opt.XAxis
	}
	ms := func(t time.Time) float64 { return float64(t.UnixMilli()) }

	got := axis(nil)
	assert.Nil(t, got.Min, "no releases, ECharts picks the bounds")
	assert.Nil(t, got.Max)
	got = axis([]feed.Episode{{File: "in.mp3", Published: t0.Add(5 * time.Minute)}})
	assert.Nil(t, got.Min, "a release among the bars leaves the bounds alone")
	assert.Nil(t, got.Max)

	got = axis([]feed.Episode{
		{File: "early.mp3", Published: t0.Add(-10 * time.Hour)},
		{File: "earlier.mp3", Published: t0.Add(-11 * time.Hour)},
		{File: "in.mp3", Published: t0.Add(5 * time.Minute)},
		{File: "late.mp3", Published: t0.Add(2 * time.Hour)},
	})
	assert.InDelta(t, ms(t0.Add(-11*time.Hour)), got.Min, 0, "the axis reaches the earliest release before the bars")
	assert.InDelta(t, ms(t0.Add(2*time.Hour)), got.Max, 0, "and the release after them")
}
