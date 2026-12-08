package web

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
)

func TestComputeEpisode(t *testing.T) {
	loc := time.FixedZone("test", 3*3600)
	day := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC) // 23:00 on 5 December in loc
	candle := func(at time.Time, files map[string]int) store.Candle {
		return store.Candle{StartMinute: at, Nodes: map[string]store.Info{store.AllNode: {Files: files}}}
	}
	candles := []store.Candle{
		candle(day, map[string]int{"/rt_podcast931.mp3": 3, "/rt_podcast930.mp3": 9, "/old_rt_podcast931.mp3": 7}),
		candle(day.Add(2*time.Hour), map[string]int{"/radio-t/media/rt_podcast931.mp3": 2}),              // 01:00 on 6 December in loc
		candle(day.Add(72*time.Hour), map[string]int{"/rt_podcast931.mp3": 1, "/rt_podcast9310.mp3": 5}), // 23:00 on 8 December
	}
	ep, err := computeEpisode(candles, "rt_podcast931.mp3", feed.Episode{}, false, loc)
	require.NoError(t, err)
	assert.Equal(t, "rt_podcast931.mp3", ep.Name)
	assert.Equal(t, 6, ep.Downloads, "every path of the file, no other file")
	assert.Equal(t, "2026-12-05T20:00:00Z", ep.First)
	assert.Equal(t, "5 Dec 2026 23:00", ep.FirstLbl)

	var opt echartsEpisodeOption
	require.NoError(t, json.Unmarshal([]byte(ep.ChartJSON), &opt))
	assert.Equal(t, []string{"5 Dec 2026", "6 Dec 2026", "7 Dec 2026", "8 Dec 2026"}, opt.XAxis.Data, "days in loc, empty days included")
	assert.Equal(t, []int{3, 2, 0, 1}, opt.Series[0].Data)
	assert.Equal(t, []int{3, 5, 5, 6}, opt.Series[1].Data, "running total")

	_, err = computeEpisode(candles, "rt_podcast1.mp3", feed.Episode{}, false, loc)
	assert.ErrorIs(t, err, errNoEpisode)
}

// recordList serves records from memory the way store.Bolt does
type recordList []store.Record

func (l recordList) FileDownloads(_ context.Context, name string, fn func(store.Record) error) error {
	for _, r := range l {
		if r.Counted && filepath.Base(r.File) == name {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l recordList) CountedListeners(_ context.Context, to time.Time, fn func([]byte, time.Time) error) error {
	for _, r := range l {
		if r.Counted && r.End.Before(to) {
			if err := fn([]byte(r.Listener), r.End); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestBuildEpisodeChartOneDay(t *testing.T) {
	var opt echartsEpisodeOption
	require.NoError(t, json.Unmarshal([]byte(buildEpisodeChart(map[time.Time]int{dayStart(2026, 12, 5, time.UTC): 3}, time.Time{})), &opt))
	require.NotNil(t, opt.Series[1].ShowSymbol)
	assert.True(t, *opt.Series[1].ShowSymbol, "a one-day line shows its point")
	require.NoError(t, json.Unmarshal([]byte(buildEpisodeChart(map[time.Time]int{
		dayStart(2026, 12, 5, time.UTC): 3, dayStart(2026, 12, 6, time.UTC): 1}, time.Time{})), &opt))
	assert.False(t, *opt.Series[1].ShowSymbol)
}

func TestBuildEpisodeChartSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	// clocks go from 23:59:59 on 5 September 2026 to 01:00 on 6 September, so 6 September has
	// no midnight
	daily := map[time.Time]int{dayStart(2026, 9, 4, loc): 1, dayStart(2026, 9, 7, loc): 2}
	done := make(chan template.JS)
	go func() { done <- buildEpisodeChart(daily, time.Time{}) }()
	var js template.JS
	select {
	case js = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the day loop does not end")
	}
	var opt echartsEpisodeOption
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	assert.Equal(t, []string{"4 Sep 2026", "5 Sep 2026", "6 Sep 2026", "7 Sep 2026"}, opt.XAxis.Data)
	assert.Equal(t, []int{1, 0, 0, 2}, opt.Series[0].Data)
}

func TestComputeListeners(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	ep := "/rt_podcast931.mp3"
	recs := recordList{
		{End: t0.Add(-48 * time.Hour), Listener: "a", File: "/rt_podcast930.mp3", Counted: true}, // a downloaded an earlier episode
		{End: t0, Listener: "a", File: ep, Counted: true, App: "Overcast", Device: "mobile", Country: "DE", City: "Berlin"},
		{End: t0.Add(time.Hour), Listener: "b", File: ep, Counted: true, Country: "DE"},        // no app, device or city
		{End: t0.Add(2 * time.Hour), Listener: "b", File: "/rt_podcast930.mp3", Counted: true}, // after b's first: not returning
		{End: t0.Add(3 * time.Hour), Listener: "c", File: "/radio-t/media/rt_podcast931.mp3", Counted: true, App: "Overcast",
			Device: "mobile", Country: "GB", City: "London"},
		{End: t0.Add(-time.Hour), Listener: "c", File: "/rt_podcast930.mp3"},                        // not counted: not returning
		{End: t0.Add(-time.Hour), Listener: "d", File: "/rt_podcast930.mp3", Counted: true},         // never downloaded the episode
		{End: t0.Add(4 * time.Hour), Listener: "a", File: ep, Counted: true, App: "Overcast"},       // a again, a day later window
		{End: t0.Add(-time.Minute), Listener: "e", File: "/rt_podcast929.mp3", Counted: true},       // e returns, its first
		{End: t0.Add(5 * time.Hour), Listener: "e", File: ep, Counted: true, App: "Apple Podcasts"}, // is the latest
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].End.Before(recs[j].End) }) // the store's order
	got, err := computeListeners(context.Background(), recs, "rt_podcast931.mp3")
	require.NoError(t, err)
	assert.Equal(t, 5, got.Downloads)
	assert.Equal(t, 4, got.Unique)
	assert.Equal(t, 2, got.Returning, "a and e downloaded another episode first")
	assert.Equal(t, []ShareStats{
		{Name: "Overcast", Count: 3, Share: 60, Percent: 100},
		{Name: "Apple Podcasts", Count: 1, Share: 20, Percent: 100.0 / 3},
		{Name: unrecognisedApp, Count: 1, Share: 20, Percent: 100.0 / 3},
	}, got.Apps)
	assert.Equal(t, "Unknown", got.Devices[0].Name, "three downloads without a device")
	assert.Equal(t, []ShareStats{{Name: "Germany", Count: 2, Share: 40, Percent: 100}, {Name: "United Kingdom", Count: 1, Share: 20, Percent: 50}},
		got.Countries)
	assert.Equal(t, []string{"Berlin, Germany", "London, United Kingdom"}, []string{got.Cities[0].Name, got.Cities[1].Name})

	got, err = computeListeners(context.Background(), recs, "rt_podcast1.mp3")
	require.NoError(t, err)
	assert.Equal(t, &ListenerData{}, got, "no records of the file")
}

func TestShareRowsLimit(t *testing.T) {
	counts := map[string]int{}
	for i := range episodeTopRows + 5 {
		counts[string(rune('a'+i))] = i + 1
	}
	rows := shareRows(counts, 100)
	require.Len(t, rows, episodeTopRows)
	assert.Equal(t, episodeTopRows, cap(rows), "the rows not shown are not kept")
	assert.Equal(t, episodeTopRows+5, rows[0].Count)
}

func TestSharedCache(t *testing.T) {
	var c sharedCache[*ListenerData]
	now := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	compute := func() (*ListenerData, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return &ListenerData{Unique: int(calls.Load())}, nil
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			got, err := c.get("e.mp3", now, episodeCacheTTL, compute)
			assert.NoError(t, err)
			assert.Equal(t, 1, got.Unique)
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), calls.Load(), "concurrent requests share one read")

	got, _ := c.get("e.mp3", now.Add(episodeCacheTTL-time.Second), episodeCacheTTL, compute)
	assert.Equal(t, 1, got.Unique, "reused within the TTL")
	got, _ = c.get("e.mp3", now.Add(episodeCacheTTL), episodeCacheTTL, compute)
	assert.Equal(t, 2, got.Unique, "read again after it")

	fail := errors.New("boom")
	_, err := c.get("f.mp3", now, episodeCacheTTL, func() (*ListenerData, error) { return nil, fail })
	require.ErrorIs(t, err, fail)
	got, err = c.get("f.mp3", now, episodeCacheTTL, compute)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Unique, "an error is not kept")
}

func TestServerEpisodePage(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	first := now.Add(-48 * time.Hour)
	require.NoError(t, engine.SaveBatch(store.Batch{
		Candles: []store.Candle{
			{StartMinute: first, Nodes: map[string]store.Info{store.AllNode: {Volume: 2, Files: map[string]int{"/rt_podcast931.mp3": 2}}}},
			{StartMinute: first.Add(time.Hour), Nodes: map[string]store.Info{store.AllNode: {Volume: 1,
				Files: map[string]int{"/radio-t/media/rt_podcast931.mp3": 1}}}},
		},
		Records: []store.Record{
			{End: first.Add(-time.Hour), Listener: "a", File: "/rt_podcast930.mp3", Counted: true},
			{End: first, Listener: "a", File: "/rt_podcast931.mp3", Counted: true, App: "Overcast", Country: "DE", City: "Berlin"},
			{End: first, Listener: "b", File: "/rt_podcast931.mp3", Counted: true, App: "<b>bold</b>"},
		},
	}))
	get := func(t *testing.T, srv *Server, query string) (int, string) {
		t.Helper()
		ts := httptest.NewServer(srv.routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/episode" + query) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(b)
	}
	srv := &Server{Engine: engine, Aggregator: &store.Aggregator{}, Records: engine, now: func() time.Time { return now },
		GeoCredit: geo.Credit{Text: "IP geolocation by", Link: "DB-IP", URL: "https://db-ip.com"}}

	code, body := get(t, srv, "?file=rt_podcast931.mp3")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "<h1>rt_podcast931.mp3</h1>")
	assert.Contains(t, body, "<h3>3</h3><small>downloads</small>", "both paths")
	assert.Contains(t, body, "<h3>2</h3><small>listeners</small>")
	assert.Contains(t, body, "<h3>1</h3><small>returning listeners</small>")
	assert.Contains(t, body, "2 of the episode's 3 downloads by then have a request record")
	assert.Contains(t, body, "<td>Berlin, Germany</td>")
	assert.Contains(t, body, "&lt;b&gt;bold&lt;/b&gt;", "names are escaped")
	assert.Contains(t, body, `id="episode-chart"`)
	assert.Contains(t, body, `<time datetime="2026-12-05T12:00:00Z">`, "the server's label, with its year, is kept")
	assert.Contains(t, body, "DB-IP", "the GeoIP credit goes with the cities")

	code, body = get(t, &Server{Engine: engine, Aggregator: &store.Aggregator{}, now: func() time.Time { return now }}, "?file=rt_podcast931.mp3")
	require.Equal(t, http.StatusOK, code)
	assert.NotContains(t, body, "listeners", "no records source, no listener figures")

	require.NoError(t, engine.Save(store.Candle{StartMinute: first.Add(2 * time.Hour),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 4, Files: map[string]int{"/old.mp3": 4}}}}))
	code, body = get(t, srv, "?file=old.mp3")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "0 of the episode's 4 downloads by then have a request record.", "coverage shows with no records")
	assert.NotContains(t, body, "<h3>Apps</h3>")

	// figures read from the cache are compared with the total they were read with
	require.NoError(t, engine.Save(store.Candle{StartMinute: first.Add(3 * time.Hour),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 5, Files: map[string]int{"/rt_podcast931.mp3": 5}}}}))
	code, body = get(t, srv, "?file=rt_podcast931.mp3")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "<h3>8</h3><small>downloads</small>", "the total is current")
	assert.Contains(t, body, "2 of the episode's 3 downloads by then have a request record", "the cached figures keep theirs")

	code, _ = get(t, srv, "?file=rt_podcast1.mp3")
	assert.Equal(t, http.StatusNotFound, code)
	for _, bad := range []string{"", "?file=", "?file=/rt_podcast931.mp3", "?file=a/rt_podcast931.mp3", "?file=..", "?file=."} {
		code, _ = get(t, srv, bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
}

func TestServerEpisodePageWebappOverride(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	require.NoError(t, engine.Save(store.Candle{StartMinute: now.Add(-time.Hour),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Files: map[string]int{"/e.mp3": 1}}}}))

	// a template directory copied before the episode page: its layout has its own head, and
	// it has no episode.html or partials/page-head.html
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates", "partials"), 0o750))
	layout, err := templateFS.ReadFile("templates/layout.html")
	require.NoError(t, err)
	require.Contains(t, string(layout), `{{template "page-head"}}`)
	// it calls a head of its own, defined in its partials/head.html, the name the embedded
	// shared head file had before
	oldLayout := []byte(strings.Replace(string(layout), `{{template "page-head"}}`, `{{template "head" .}}`, 1))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "layout.html"), oldLayout, 0o600))
	dash, err := templateFS.ReadFile("templates/dashboard.html")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "dashboard.html"), dash, 0o600))
	partials, err := templateFS.ReadDir("templates/partials")
	require.NoError(t, err)
	for _, p := range partials {
		if p.Name() == "page-head.html" {
			continue
		}
		data, e := templateFS.ReadFile("templates/partials/" + p.Name())
		require.NoError(t, e)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", p.Name()), data, 0o600))
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", "head.html"),
		[]byte(`{{define "head"}}<title>RLB Stats</title><meta name="old-layout">{{end}}`), 0o600))

	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, WebappDir: dir,
		now: func() time.Time { return now }}).routes())
	defer ts.Close()
	for path, want := range map[string]string{"/": `<meta name="old-layout">`, "/episode?file=e.mp3": "<h1>e.mp3</h1>"} {
		resp, err := http.Get(ts.URL + path) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Contains(t, string(b), want, path)
	}
}

func TestServerPartialTemplateOverride(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	require.NoError(t, engine.Save(store.Candle{StartMinute: now.Add(-time.Hour),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Files: map[string]int{"/e.mp3": 1}}}}))

	// a directory with one changed partial and nothing else: the rest comes from the binary
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates", "partials"), 0o750))
	files, err := templateFS.ReadFile("templates/partials/files.html")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", "files.html"),
		[]byte(strings.Replace(string(files), "<h2>Top Files</h2>", "<h2>Top Files from disk</h2>", 1)), 0o600))

	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, WebappDir: dir,
		now: func() time.Time { return now }}).routes())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(b), "<h2>Top Files from disk</h2>")
	assert.Contains(t, string(b), "<h2>Peak Hours</h2>", "a partial the directory lacks comes from the binary")

	// a saved copy of a page beside it is not a page, and a bracket in a partial's name is
	// not a pattern
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "dashboard.previous.html"), []byte(`{{define "dashboard"}}stale{{end}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", "extra[1].html"),
		[]byte(`{{define "extra"}}<p>extra partial from disk</p>{{end}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", "files.html"),
		[]byte(strings.Replace(string(files), "<h2>Top Files</h2>", `<h2>Top Files from disk</h2>{{template "extra"}}`, 1)), 0o600))
	// a layout whose block gives the dashboard a default keeps the one dashboard.html defines
	layout, err := templateFS.ReadFile("templates/layout.html")
	require.NoError(t, err)
	require.Contains(t, string(layout), `{{template "dashboard" .}}`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "layout.html"),
		[]byte(strings.Replace(string(layout), `{{template "dashboard" .}}`, `{{block "dashboard" .}}Loading{{end}}`, 1)), 0o600))

	// a directory that empties a partial keeps it empty
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", "heatmap.html"), []byte(`{{define "heatmap"}}{{end}}`), 0o600))
	ts2 := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, WebappDir: dir,
		now: func() time.Time { return now }}).routes())
	defer ts2.Close()
	resp, err = http.Get(ts2.URL + "/") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotContains(t, string(b), "<h2>Peak Hours</h2>")
	assert.Contains(t, string(b), "<h2>Top Files from disk</h2>", "the directory is still used")
	assert.Contains(t, string(b), "extra partial from disk", "a partial only the directory has")
	assert.NotContains(t, string(b), "stale")
	assert.NotContains(t, string(b), "Loading", "dashboard.html's dashboard, not the layout's default")
	assert.Contains(t, string(b), "<h2>Download History</h2>")
}
