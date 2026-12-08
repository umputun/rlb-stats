package web

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

func TestComputeVelocity(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var candles []store.Candle
	add := func(at time.Time, files map[string]int) {
		candles = append(candles, store.Candle{StartMinute: at, Nodes: map[string]store.Info{store.AllNode: {Files: files}}})
	}
	// back catalogue downloaded from the first minute of the history, and an old episode first
	// requested later but far below a release's first day
	add(start, map[string]int{"/rt_podcast900.mp3": 5})
	add(start.Add(30*time.Hour), map[string]int{"/rt_podcast700.mp3": 2})
	// two releases a week apart: 100 then 40 in the first hours, 10 on day two
	for _, rel := range []struct {
		file string
		at   time.Time
	}{{"/rt_podcast901.mp3", start.Add(2 * 24 * time.Hour)}, {"/rt_podcast902.mp3", start.Add(9 * 24 * time.Hour)}} {
		add(rel.at, map[string]int{rel.file: 100})
		add(rel.at.Add(90*time.Minute), map[string]int{rel.file: 40})
		add(rel.at.Add(30*time.Hour), map[string]int{rel.file: 10, "/rt_podcast900.mp3": 1})
	}
	now := start.Add(9*24*time.Hour + 36*time.Hour) // the second release is 36 hours old

	curves := computeVelocity(candles, now, 8)
	require.Len(t, curves, 2, "only the two releases count as episodes")
	assert.Equal(t, "/rt_podcast902.mp3", curves[0].name, "newest first")
	assert.Equal(t, "/rt_podcast901.mp3", curves[1].name)

	assert.Equal(t, 37, len(curves[0].hourly), "a 36-hour-old episode has 37 started hours")
	assert.Equal(t, 140, curves[0].countAt(24))
	assert.Equal(t, -1, curves[0].countAt(48), "younger than 48 hours")
	assert.Equal(t, velocityHours, len(curves[1].hourly), "followed for a week, no further")
	assert.Equal(t, 140, curves[1].countAt(24))
	assert.Equal(t, 150, curves[1].countAt(48))
	assert.Equal(t, 150, curves[1].countAt(velocityHours))

	assert.Len(t, computeVelocity(candles, now, 1), 1, "limit")
	assert.Empty(t, computeVelocity(nil, now, 8))
}

func TestBuildVelocityData(t *testing.T) {
	first := time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC)
	curves := []episodeCurve{{name: "/rtfiles/rt_podcast935.mp3", first: first, age: 3*time.Hour + 30*time.Minute,
		hourly: []int{100, 40, 0, 10}}}

	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	d := buildVelocityData(curves, "24h", kolkata)
	assert.Equal(t, "24h", d.Horizon)
	require.Len(t, d.Episodes, 1)
	assert.Equal(t, EpisodeStat{Name: "rt_podcast935", File: "rt_podcast935.mp3", First: "2026-11-03T21:00:00Z",
		FirstLbl: "2026-11-04 02:30", At24: -1, At48: -1, At7d: -1}, d.Episodes[0], "labelled in the dashboard's zone")

	var opt struct {
		XAxis  struct{ Max int } `json:"xAxis"`
		Series []struct {
			Name string
			Data [][]float64
		}
	}
	require.NoError(t, json.Unmarshal([]byte(d.ChartJSON), &opt))
	assert.Equal(t, 24, opt.XAxis.Max)
	require.Len(t, opt.Series, 1)
	assert.Equal(t, "rt_podcast935", opt.Series[0].Name)
	assert.Equal(t, [][]float64{{0, 0}, {1, 100}, {2, 140}, {3, 140}, {3.5, 150}}, opt.Series[0].Data,
		"cumulative at the end of each hour, the running hour ending at the episode's age")
}

func TestComputeVelocityYoungAndBoundary(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var candles []store.Candle
	add := func(at time.Time, file string, n int) {
		candles = append(candles, store.Candle{StartMinute: at, Nodes: map[string]store.Info{store.AllNode: {Files: map[string]int{file: n}}}})
	}
	add(start, "/rt_podcast900.mp3", 5)
	old := start.Add(2 * 24 * time.Hour)
	add(old, "/rt_podcast901.mp3", 2000)                  // first hour of a full release
	add(old.Add(5*time.Hour), "/rt_podcast901.mp3", 8000) // the rest of its first day
	young := start.Add(9 * 24 * time.Hour)
	add(young, "/rt_podcast902.mp3", 1500)                  // 15% of the old release's first day, 75% of its first hour
	add(young.Add(5*time.Hour), "/rt_podcast902.mp3", 1000) // 25% of the old release's first day by the end of its own
	add(young.Add(5*time.Minute), "/rt_podcast700.mp3", 3)  // back catalogue first requested now

	// upTo keeps the candles a dashboard would see at now
	upTo := func(now time.Time) []store.Candle {
		var res []store.Candle
		for _, c := range candles {
			if !c.StartMinute.After(now) {
				res = append(res, c)
			}
		}
		return res
	}

	t.Run("a release 40 minutes old is compared with others' first hour", func(t *testing.T) {
		curves := computeVelocity(upTo(young.Add(40*time.Minute)), young.Add(40*time.Minute), 8)
		require.Len(t, curves, 2)
		assert.Equal(t, "/rt_podcast902.mp3", curves[0].name)
		assert.Equal(t, -1, curves[0].countAt(24))
	})

	t.Run("a release 10 minutes old is compared with the first 10 minutes of the best one", func(t *testing.T) {
		// the best release's first hour held 2000; a new one with 340 in 10 minutes keeps that pace
		early := append(upTo(young.Add(-time.Minute)), store.Candle{StartMinute: young, Nodes: map[string]store.Info{store.AllNode: {
			Files: map[string]int{"/rt_podcast903.mp3": 340}}}})
		curves := computeVelocity(early, young.Add(10*time.Minute), 8)
		require.Len(t, curves, 2)
		assert.Equal(t, "/rt_podcast903.mp3", curves[0].name)
	})

	t.Run("a day's count shows only once the day is over", func(t *testing.T) {
		curves := computeVelocity(upTo(young.Add(23*time.Hour+50*time.Minute)), young.Add(23*time.Hour+50*time.Minute), 8)
		require.Len(t, curves, 2)
		assert.Equal(t, -1, curves[0].countAt(24), "23h50m old")
		curves = computeVelocity(upTo(young.Add(24*time.Hour)), young.Add(24*time.Hour), 8)
		assert.Equal(t, 2500, curves[0].countAt(24), "24h old")
	})
}

func TestComputeVelocityComparesWholeDays(t *testing.T) {
	// best release 1000 in its first day; X has 190 in its first day, a 19% share, and 20 more
	// in hour 24, which must not lift it over the fifth
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	best, x := start.Add(2*24*time.Hour), start.Add(5*24*time.Hour)
	candles := []store.Candle{
		{StartMinute: start, Nodes: map[string]store.Info{store.AllNode: {Files: map[string]int{"/old.mp3": 1}}}},
		{StartMinute: best, Nodes: map[string]store.Info{store.AllNode: {Files: map[string]int{"/best.mp3": 1000}}}},
		{StartMinute: x, Nodes: map[string]store.Info{store.AllNode: {Files: map[string]int{"/x.mp3": 190}}}},
		{StartMinute: x.Add(24*time.Hour + 10*time.Minute), Nodes: map[string]store.Info{store.AllNode: {Files: map[string]int{"/x.mp3": 20}}}},
	}
	curves := computeVelocity(candles, x.Add(3*24*time.Hour), 8)
	require.Len(t, curves, 1)
	assert.Equal(t, "/best.mp3", curves[0].name)
}
