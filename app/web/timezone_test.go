package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

func TestWallMillis(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	assert.Equal(t, at.UnixMilli(), wallMillis(at, time.UTC))
	assert.Equal(t, at.UnixMilli()+(5*60+30)*60*1000, wallMillis(at, kolkata), "the zone's wall clock read as UTC")

	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	summer := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, summer.UnixMilli()+2*60*60*1000, wallMillis(summer, berlin), "the offset of that moment, summer time")
	assert.Equal(t, at.UnixMilli()+60*60*1000, wallMillis(at, berlin), "and winter time")
}

func TestComputeHeatmapZone(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	// Sunday 23:30 UTC is Monday 05:00 in Kolkata
	candles := []store.Candle{{StartMinute: time.Date(2026, 12, 6, 23, 30, 0, 0, time.UTC),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 7}}}}
	value := func(cells []HeatmapCell, hour, weekday int) int {
		for _, c := range cells {
			if c.Hour == hour && c.Weekday == weekday {
				return c.Value
			}
		}
		return -1
	}
	assert.Equal(t, 7, value(computeHeatmap(candles, store.AllNode, time.UTC), 23, 6), "Sunday 23:00 in UTC")
	assert.Equal(t, 7, value(computeHeatmap(candles, store.AllNode, kolkata), 5, 0), "Monday 05:00 in Kolkata")
}

func TestComputeStreamZone(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	sat := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	src := sessionList{{End: sat.Add(30 * time.Minute), Duration: 30 * 60 * 1000, Timed: true, Listener: "a", Stream: true}}
	data, err := computeStream(t.Context(), src, sat.Add(time.Hour), 0, kolkata)
	require.NoError(t, err)
	require.Len(t, data.Broadcasts, 1)
	assert.Equal(t, "2026-12-06 01:30", data.Broadcasts[0].StartLbl, "labelled in the zone")
	assert.Equal(t, "2026-12-06 02:00", data.Broadcasts[0].EndLbl)
	var opt struct {
		UseUTC bool `json:"useUTC"`
		Series []struct {
			Data [][]int64 `json:"data"`
		} `json:"series"`
	}
	require.NoError(t, json.Unmarshal([]byte(data.ChartJSON), &opt))
	assert.True(t, opt.UseUTC)
	require.NotEmpty(t, opt.Series[0].Data)
	assert.Equal(t, wallMillis(sat, kolkata), opt.Series[0].Data[0][0], "the chart's minutes are the zone's wall times")
}

func TestServerTimeZone(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	minute := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	require.NoError(t, engine.Save(store.Candle{StartMinute: minute, Nodes: map[string]store.Info{
		store.AllNode: {Volume: 3, Files: map[string]int{"/rt_podcast931.mp3": 3}}}}))
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	get := func(srv *Server, path string) string {
		t.Helper()
		ts := httptest.NewServer(srv.routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + path) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return string(b)
	}

	srv := &Server{Engine: engine, Aggregator: &store.Aggregator{}, Location: kolkata, now: func() time.Time { return now }}
	body := get(srv, "/fragment/dashboard?period=24h")
	assert.Contains(t, body, "Days, hours and times are in Asia/Kolkata.")
	assert.Contains(t, body, `<time datetime="2026-12-07T11:00:00Z">2026-12-07 16:30</time>`, "the table's rows in the zone")
	assert.NotContains(t, body, "data-local", "no row is rewritten into the viewer's zone")
	var opt struct {
		UseUTC bool `json:"useUTC"`
		Series []struct {
			Data [][2]int64 `json:"data"`
		} `json:"series"`
	}
	const open = `<script type="application/json" id="chart-data">`
	i := strings.Index(body, open)
	require.GreaterOrEqual(t, i, 0)
	require.NoError(t, json.NewDecoder(strings.NewReader(body[i+len(open):])).Decode(&opt))
	assert.True(t, opt.UseUTC, "the chart draws the given wall times as UTC")
	require.NotEmpty(t, opt.Series)
	require.NotEmpty(t, opt.Series[0].Data)
	assert.Equal(t, wallMillis(time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), kolkata), opt.Series[0].Data[0][0])

	ep := get(srv, "/episode?file=rt_podcast931.mp3")
	assert.Contains(t, ep, "Days and times are in Asia/Kolkata.")
	assert.Contains(t, ep, "7 Dec 2026 16:30", "first download in the zone")

	assert.Contains(t, get(&Server{Engine: engine, Aggregator: &store.Aggregator{}, now: func() time.Time { return now }},
		"/fragment/dashboard?period=24h"), "Days, hours and times are in UTC.", "UTC without a zone set")
}

func TestBuildChartDataRepeatedHour(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	// on 25 October 2026 Berlin's clocks go back from 03:00 CEST to 02:00 CET: 00:00Z-00:45Z is
	// 02:00-02:45 CEST and 01:00Z-01:45Z is 02:00-02:45 CET
	var candles []store.Candle
	for q := range 9 { // every quarter hour from 00:00Z to 02:00Z, with q+1 downloads
		candles = append(candles, store.Candle{StartMinute: time.Date(2026, 10, 25, 0, 15*q, 0, 0, time.UTC),
			Nodes: map[string]store.Info{store.AllNode: {Volume: q + 1}}})
	}
	js, rows := buildChartData(t.Context(), candles, 15*time.Minute, store.AllNode, time.Time{}, time.Time{}, berlin, nil)
	var labels []string
	for _, r := range rows {
		labels = append(labels, r.Label)
	}
	assert.Equal(t, []string{"2026-10-25 03:00",
		"2026-10-25 02:45 CET", "2026-10-25 02:30 CET", "2026-10-25 02:15 CET", "2026-10-25 02:00 CET",
		"2026-10-25 02:45 CEST", "2026-10-25 02:30 CEST", "2026-10-25 02:15 CEST", "2026-10-25 02:00 CEST"}, labels,
		"the table keeps every bucket, the repeated ones told apart by the zone's abbreviation")
	var opt struct {
		Series []struct {
			Data [][2]int64 `json:"data"`
		} `json:"series"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	points := opt.Series[0].Data
	require.Len(t, points, 5, "one bar per wall time: 02:00, 02:15, 02:30, 02:45 and 03:00")
	for i := 1; i < len(points); i++ {
		assert.Greater(t, points[i][0], points[i-1][0], "bars go forward in time")
	}
	assert.Equal(t, [][2]int64{
		{wallMillis(candles[0].StartMinute, berlin), 1 + 5}, {wallMillis(candles[1].StartMinute, berlin), 2 + 6},
		{wallMillis(candles[2].StartMinute, berlin), 3 + 7}, {wallMillis(candles[3].StartMinute, berlin), 4 + 8},
		{wallMillis(candles[8].StartMinute, berlin), 9},
	}, points, "each wall time's bar sums its CEST and CET buckets")
}

func TestBuildStreamChartRepeatedHour(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	start := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC) // 02:30 CEST, across the clock change
	js := buildStreamChart([]session{{listener: "a", start: start, end: start.Add(90 * time.Minute)}}, berlin)
	var opt struct {
		Series []struct {
			Data [][]int64 `json:"data"`
		} `json:"series"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	points := opt.Series[0].Data
	require.NotEmpty(t, points)
	for i := 1; i < len(points); i++ {
		require.Greater(t, points[i][0], points[i-1][0], "the line goes forward at point %d", i)
	}
	assert.Len(t, points, 61, "02:00 to 03:00 wall time once: the 02:30-02:59 CEST minutes share the points of 02:30-02:59 CET")
	assert.Equal(t, wallMillis(start.Add(90*time.Minute), berlin), points[len(points)-1][0], "and ends at the session's end")

	// two listeners at 02:35-02:44 CEST and one at the same wall times in CET: the point keeps two
	at := func(h, m int) time.Time { return time.Date(2026, 10, 25, h, m, 0, 0, time.UTC) }
	js = buildStreamChart([]session{
		{listener: "a", start: at(0, 30), end: at(0, 50)},
		{listener: "b", start: at(0, 35), end: at(0, 45)},
		{listener: "c", start: at(1, 30), end: at(2, 0)},
	}, berlin)
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	for _, p := range opt.Series[0].Data {
		if p[0] == wallMillis(at(0, 40), berlin) {
			assert.Equal(t, int64(2), p[1], "02:40 keeps the busier of its two minutes")
			return
		}
	}
	t.Fatal("no point at 02:40")
}

func TestBroadcastStatClockChange(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	start := time.Date(2026, 10, 25, 0, 15, 0, 0, time.UTC) // 02:15 CEST; an hour later is 02:15 CET
	st := broadcastStat([]session{{listener: "a", start: start, end: start.Add(time.Hour)}}, berlin)
	assert.Equal(t, "2026-10-25 02:15 CEST", st.StartLbl)
	assert.Equal(t, "2026-10-25 02:15 CET", st.EndLbl, "the same wall time told apart")
	st = broadcastStat([]session{{listener: "a", start: start.Add(24 * time.Hour), end: start.Add(25 * time.Hour)}}, berlin)
	assert.Equal(t, "2026-10-26 01:15", st.StartLbl, "no abbreviation without a clock change")
}
