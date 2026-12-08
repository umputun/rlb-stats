package web

import (
	"bytes"
	"context"
	"encoding/json"
	"html/template"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

func TestComputeSummary(t *testing.T) {
	tests := []struct {
		name    string
		candles []store.Candle
		want    int
	}{
		{
			name:    "empty candles",
			candles: nil,
			want:    0,
		},
		{
			name: "single candle with all node",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 42}}},
			},
			want: 42,
		},
		{
			name: "multiple candles summed",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 10}, "node1": {Volume: 5}}},
				{Nodes: map[string]store.Info{"all": {Volume: 20}, "node2": {Volume: 15}}},
				{Nodes: map[string]store.Info{"all": {Volume: 30}}},
			},
			want: 60,
		},
		{
			name: "candle without all node",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"node1": {Volume: 100}}},
			},
			want: 0,
		},
		{
			name: "mixed candles with and without all node",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 10}}},
				{Nodes: map[string]store.Info{"node1": {Volume: 100}}},
				{Nodes: map[string]store.Info{"all": {Volume: 5}}},
			},
			want: 15,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := computeSummary(tc.candles, store.AllNode)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestComputeSummaryBytes(t *testing.T) {
	candles := []store.Candle{
		{Nodes: map[string]store.Info{"all": {Volume: 2, Bytes: 1500}}},
		{Nodes: map[string]store.Info{"all": {Volume: 3, Bytes: 2500}}},
		{Nodes: map[string]store.Info{"node1": {Volume: 10, Bytes: 999}}}, // ignored, not AllNode
	}
	count, bytesSum := computeSummary(candles, store.AllNode)
	assert.Equal(t, 5, count)
	assert.Equal(t, int64(4000), bytesSum)
}

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{500, "500 B"},
		{1024, "1.00 KB"},
		{1536, "1.50 KB"},
		{1024 * 1024, "1.00 MB"},
		{int64(2.5 * 1024 * 1024), "2.50 MB"},
		{1024 * 1024 * 1024, "1.00 GB"},
		{int64(2236416), "2.13 MB"}, // the e2e sum: 2097152 + 139264
	}
	for _, c := range cases {
		assert.Equal(t, c.want, humanBytes(c.in), "humanBytes(%d)", c.in)
	}
}

func TestComputeTopCountries(t *testing.T) {
	candles := []store.Candle{
		{Nodes: map[string]store.Info{"all": {Volume: 3, Countries: map[string]int{"US": 2, "DE": 1}}}},
		{Nodes: map[string]store.Info{"all": {Volume: 2, Countries: map[string]int{"US": 1, "GB": 1}}}},
		{Nodes: map[string]store.Info{"all": {Volume: 1, Countries: map[string]int{}}}},             // empty map, ignored
		{Nodes: map[string]store.Info{"node1": {Volume: 100, Countries: map[string]int{"XX": 10}}}}, // non-all ignored
	}
	got := computeTopCountries(candles, 10)
	assert.Equal(t, []CountryStats{
		{Code: "US", Name: "United States", Count: 3, Percent: 100},
		{Code: "DE", Name: "Germany", Count: 1, Percent: 33},
		{Code: "GB", Name: "United Kingdom", Count: 1, Percent: 33},
	}, got)
}

func TestComputeTopApps(t *testing.T) {
	candles := []store.Candle{
		{Nodes: map[string]store.Info{"all": {Volume: 5, Apps: map[string]int{"Overcast": 3, store.UnknownApp: 1, "Spotify": 1}}}},
		{Nodes: map[string]store.Info{"all": {Volume: 3, Apps: map[string]int{"Overcast": 2, "Spotify": 1}}}},
		{Nodes: map[string]store.Info{"all": {Volume: 4}}},                                         // stored before apps were counted
		{Nodes: map[string]store.Info{"node1": {Volume: 100, Apps: map[string]int{"Castro": 10}}}}, // non-all ignored
	}
	got := computeTopApps(candles, 2)
	assert.Equal(t, AppsData{
		Rows: []AppStats{
			{Name: "Overcast", Count: 5, Share: "62.5%", Percent: 100},
			{Name: "Spotify", Count: 2, Share: "25.0%", Percent: 40},
		},
		WithApp: 8, Downloads: 12,
	}, got, "shares are of the downloads with an app, all of them and not only the rows shown")

	got = computeTopApps(candles[:1], 10)
	assert.Equal(t, AppStats{Name: "Unrecognised", Count: 1, Share: "20.0%", Percent: 33}, got.Rows[1], "ties sort by name, and \"?\" comes first")
	assert.Empty(t, computeTopApps(candles[2:3], 10).Rows, "no apps, no rows")
}

func TestComputeTopFiles(t *testing.T) {
	tests := []struct {
		name    string
		candles []store.Candle
		limit   int
		want    []FileStats
	}{
		{
			name:    "empty candles",
			candles: nil,
			limit:   10,
			want:    []FileStats{},
		},
		{
			name: "single file",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 5, Files: map[string]int{"ep01.mp3": 5}}}},
			},
			limit: 10,
			want:  []FileStats{{Name: "ep01.mp3", Count: 5, Percent: 100}},
		},
		{
			name: "multiple files sorted and limited",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 10, Files: map[string]int{
					"ep01.mp3": 5, "ep02.mp3": 3, "ep03.mp3": 8,
				}}}},
				{Nodes: map[string]store.Info{"all": {Volume: 5, Files: map[string]int{
					"ep01.mp3": 2, "ep04.mp3": 1,
				}}}},
			},
			limit: 2,
			want: []FileStats{
				{Name: "ep03.mp3", Count: 8, Percent: 100},
				{Name: "ep01.mp3", Count: 7, Percent: 87},
			},
		},
		{
			name: "percent calculation",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 30, Files: map[string]int{
					"a.mp3": 100, "b.mp3": 50, "c.mp3": 25,
				}}}},
			},
			limit: 10,
			want: []FileStats{
				{Name: "a.mp3", Count: 100, Percent: 100},
				{Name: "b.mp3", Count: 50, Percent: 50},
				{Name: "c.mp3", Count: 25, Percent: 25},
			},
		},
		{
			name: "non-all nodes ignored",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{
					"all":   {Volume: 5, Files: map[string]int{"ep01.mp3": 5}},
					"node1": {Volume: 100, Files: map[string]int{"ep99.mp3": 100}},
				}},
			},
			limit: 10,
			want:  []FileStats{{Name: "ep01.mp3", Count: 5, Percent: 100}},
		},
		{
			name: "limit zero means no limit",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 6, Files: map[string]int{
					"a.mp3": 3, "b.mp3": 2, "c.mp3": 1,
				}}}},
			},
			limit: 0,
			want: []FileStats{
				{Name: "a.mp3", Count: 3, Percent: 100},
				{Name: "b.mp3", Count: 2, Percent: 66},
				{Name: "c.mp3", Count: 1, Percent: 33},
			},
		},
		{
			name: "per-file bytes is NOT reported — would be a proportional estimate",
			// one 100 MB download and one 1 KB range in the same minute: Volume=2,
			// Bytes=100MB+1KB. The old proportional split would have shown ~50 MB each,
			// which is misleading. We just drop the field until a real per-file bytes
			// map lands on Info.
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {
					Volume: 2,
					Bytes:  100*1024*1024 + 1024,
					Files:  map[string]int{"big.mp3": 1, "small.mp3": 1},
				}}},
			},
			limit: 10,
			want: []FileStats{
				{Name: "big.mp3", Count: 1, Percent: 100},
				{Name: "small.mp3", Count: 1, Percent: 100},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeTopFiles(tc.candles, tc.limit)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestComputeNodeStats(t *testing.T) {
	tests := []struct {
		name    string
		candles []store.Candle
		want    []NodeStats
	}{
		{
			name:    "empty candles",
			candles: nil,
			want:    []NodeStats{},
		},
		{
			name: "all node excluded",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{"all": {Volume: 100}}},
			},
			want: []NodeStats{},
		},
		{
			name: "multiple nodes sorted by volume",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{
					"all":   {Volume: 30},
					"node1": {Volume: 10},
					"node2": {Volume: 20},
				}},
				{Nodes: map[string]store.Info{
					"all":   {Volume: 15},
					"node1": {Volume: 5},
					"node3": {Volume: 15},
				}},
			},
			want: []NodeStats{
				{Name: "node2", Volume: 20, Percent: 100, HumanBytes: "0 B"},
				{Name: "node1", Volume: 15, Percent: 75, HumanBytes: "0 B"},
				{Name: "node3", Volume: 15, Percent: 75, HumanBytes: "0 B"},
			},
		},
		{
			name: "single non-all node",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{
					"all":   {Volume: 10},
					"node1": {Volume: 10},
				}},
			},
			want: []NodeStats{
				{Name: "node1", Volume: 10, Percent: 100, HumanBytes: "0 B"},
			},
		},
		{
			name: "bytes per node accumulated",
			candles: []store.Candle{
				{Nodes: map[string]store.Info{
					"all":             {Volume: 20, Bytes: 2000},
					"cdn.radio-t.com": {Volume: 20, Bytes: 2000},
				}},
				{Nodes: map[string]store.Info{
					"all":             {Volume: 5, Bytes: 500},
					"cdn.radio-t.com": {Volume: 5, Bytes: 500},
				}},
			},
			want: []NodeStats{
				{Name: "cdn.radio-t.com", Volume: 25, Bytes: 2500, HumanBytes: "2.44 KB", Percent: 100},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeNodeStats(tc.candles)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestComputeHeatmap(t *testing.T) {
	tests := []struct {
		name    string
		candles []store.Candle
		checks  func(t *testing.T, cells []HeatmapCell)
	}{
		{
			name:    "empty candles returns full 24x7 grid of zeros",
			candles: nil,
			checks: func(t *testing.T, cells []HeatmapCell) {
				require.Len(t, cells, 24*7)
				for _, c := range cells {
					assert.Zero(t, c.Value, "all cells should be zero for empty input")
				}
			},
		},
		{
			name: "single candle buckets correctly",
			candles: []store.Candle{
				{
					// Wednesday 2024-01-10 at 14:00 UTC
					StartMinute: time.Date(2024, 1, 10, 14, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 42}},
				},
			},
			checks: func(t *testing.T, cells []HeatmapCell) {
				require.Len(t, cells, 24*7)
				// Wednesday = weekday 2 (Monday=0)
				found := false
				for _, c := range cells {
					if c.Hour == 14 && c.Weekday == 2 {
						assert.Equal(t, 42, c.Value)
						found = true
					}
				}
				assert.True(t, found, "should find cell for hour=14, weekday=2 (Wednesday)")
			},
		},
		{
			name: "multiple candles same hour/day accumulate",
			candles: []store.Candle{
				{
					// Monday 2024-01-08 at 09:00
					StartMinute: time.Date(2024, 1, 8, 9, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 10}},
				},
				{
					// Monday 2024-01-15 at 09:30 (same hour, same weekday)
					StartMinute: time.Date(2024, 1, 15, 9, 30, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 15}},
				},
			},
			checks: func(t *testing.T, cells []HeatmapCell) {
				// Monday = weekday 0
				for _, c := range cells {
					if c.Hour == 9 && c.Weekday == 0 {
						assert.Equal(t, 25, c.Value)
						return
					}
				}
				t.Fatal("should find cell for hour=9, weekday=0 (Monday)")
			},
		},
		{
			name: "sunday maps to weekday 6",
			candles: []store.Candle{
				{
					// Sunday 2024-01-07 at 22:00
					StartMinute: time.Date(2024, 1, 7, 22, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 7}},
				},
			},
			checks: func(t *testing.T, cells []HeatmapCell) {
				for _, c := range cells {
					if c.Hour == 22 && c.Weekday == 6 {
						assert.Equal(t, 7, c.Value)
						return
					}
				}
				t.Fatal("should find cell for hour=22, weekday=6 (Sunday)")
			},
		},
		{
			name: "non-all nodes ignored in heatmap",
			candles: []store.Candle{
				{
					StartMinute: time.Date(2024, 1, 8, 10, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"node1": {Volume: 999}},
				},
			},
			checks: func(t *testing.T, cells []HeatmapCell) {
				for _, c := range cells {
					assert.Zero(t, c.Value, "non-all node volumes should not appear in heatmap")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cells := computeHeatmap(tc.candles, store.AllNode, time.UTC)
			tc.checks(t, cells)
		})
	}
}

func TestBuildChartData(t *testing.T) {
	tests := []struct {
		name        string
		candles     []store.Candle
		aggDuration time.Duration
		checks      func(t *testing.T, js string)
	}{
		{
			name:        "empty candles produces valid JSON",
			candles:     nil,
			aggDuration: time.Minute,
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				assert.Equal(t, "time", opt["xAxis"].(map[string]any)["type"])
				assert.Equal(t, "value", opt["yAxis"].(map[string]any)["type"])
				series := opt["series"].([]any)
				require.Len(t, series, 1)
				s := series[0].(map[string]any)
				assert.Equal(t, "bar", s["type"])
				// empty candles = empty data
				data := s["data"].([]any)
				assert.Empty(t, data)
			},
		},
		{
			name: "single candle produces correct data point",
			candles: []store.Candle{
				{
					StartMinute: time.Date(2024, 1, 10, 14, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 42}},
				},
			},
			aggDuration: time.Minute,
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				series := opt["series"].([]any)
				s := series[0].(map[string]any)
				data := s["data"].([]any)
				require.Len(t, data, 1)
				point := data[0].([]any)
				require.Len(t, point, 2)
				// timestamp in ms
				ts := int64(point[0].(float64))
				assert.Equal(t, time.Date(2024, 1, 10, 14, 0, 0, 0, time.UTC).UnixMilli(), ts)
				// volume
				assert.Equal(t, float64(42), point[1])
			},
		},
		{
			name: "aggregation groups candles",
			candles: []store.Candle{
				{
					StartMinute: time.Date(2024, 1, 10, 14, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 10}},
				},
				{
					StartMinute: time.Date(2024, 1, 10, 14, 1, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 20}},
				},
				{
					StartMinute: time.Date(2024, 1, 10, 14, 2, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 5}},
				},
			},
			aggDuration: 5 * time.Minute,
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				series := opt["series"].([]any)
				s := series[0].(map[string]any)
				data := s["data"].([]any)
				// all 3 candles within 5min window => single aggregated point
				require.Len(t, data, 1)
				point := data[0].([]any)
				assert.Equal(t, float64(35), point[1])
			},
		},
		{
			name: "has expected top-level fields",
			candles: []store.Candle{
				{
					StartMinute: time.Date(2024, 1, 10, 14, 0, 0, 0, time.UTC),
					Nodes:       map[string]store.Info{"all": {Volume: 1}},
				},
			},
			aggDuration: time.Minute,
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				assert.Contains(t, opt, "xAxis")
				assert.Contains(t, opt, "yAxis")
				assert.Contains(t, opt, "series")
				assert.Contains(t, opt, "tooltip")
				assert.Contains(t, opt, "grid")
				tooltip := opt["tooltip"].(map[string]any)
				assert.Equal(t, "axis", tooltip["trigger"])
				grid := opt["grid"].(map[string]any)
				assert.Equal(t, "10%", grid["left"])
				assert.Equal(t, "5%", grid["right"])
				assert.Equal(t, "15%", grid["bottom"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, _ := buildChartData(context.Background(), tc.candles, tc.aggDuration, store.AllNode, time.Time{}, time.Time{}, time.UTC, nil)
			tc.checks(t, string(result))
		})
	}
}

func TestBuildHeatmapData(t *testing.T) {
	tests := []struct {
		name   string
		cells  []HeatmapCell
		checks func(t *testing.T, js string)
	}{
		{
			name:  "empty cells produces valid JSON with axes",
			cells: nil,
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))

				xAxis := opt["xAxis"].(map[string]any)
				assert.Equal(t, "category", xAxis["type"])
				hours := xAxis["data"].([]any)
				require.Len(t, hours, 24)
				assert.Equal(t, "00:00", hours[0])
				assert.Equal(t, "23:00", hours[23])

				yAxis := opt["yAxis"].(map[string]any)
				assert.Equal(t, "category", yAxis["type"])
				weekdays := yAxis["data"].([]any)
				require.Len(t, weekdays, 7)
				assert.Equal(t, "Mon", weekdays[0])
				assert.Equal(t, "Sun", weekdays[6])

				series := opt["series"].([]any)
				require.Len(t, series, 1)
				s := series[0].(map[string]any)
				assert.Equal(t, "heatmap", s["type"])
			},
		},
		{
			name: "data points match input cells",
			cells: []HeatmapCell{
				{Hour: 10, Weekday: 0, Value: 100},
				{Hour: 15, Weekday: 3, Value: 50},
			},
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))

				series := opt["series"].([]any)
				s := series[0].(map[string]any)
				data := s["data"].([]any)
				require.Len(t, data, 2)

				p1 := data[0].([]any)
				assert.Equal(t, float64(10), p1[0])
				assert.Equal(t, float64(0), p1[1])
				assert.Equal(t, float64(100), p1[2])

				p2 := data[1].([]any)
				assert.Equal(t, float64(15), p2[0])
				assert.Equal(t, float64(3), p2[1])
				assert.Equal(t, float64(50), p2[2])
			},
		},
		{
			name: "visualMap max set to highest value",
			cells: []HeatmapCell{
				{Hour: 0, Weekday: 0, Value: 10},
				{Hour: 1, Weekday: 1, Value: 200},
				{Hour: 2, Weekday: 2, Value: 50},
			},
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				vm := opt["visualMap"].(map[string]any)
				assert.Equal(t, "piecewise", vm["type"])
				assert.Len(t, vm["pieces"], 5, "bands from the quietest hour's, 10-19, to the busiest's, 200-499")
				assert.Equal(t, "0", vm["right"], "the bands stand in a column right of the grid")
				assert.Equal(t, "middle", vm["top"])
				assert.NotContains(t, vm, "orient", "a horizontal row does not wrap and is wider than a phone")
			},
		},
		{
			name: "full 24x7 grid produces 168 data points",
			cells: func() []HeatmapCell {
				cells := make([]HeatmapCell, 0, 24*7)
				for h := range 24 {
					for d := range 7 {
						cells = append(cells, HeatmapCell{Hour: h, Weekday: d, Value: h + d})
					}
				}
				return cells
			}(),
			checks: func(t *testing.T, js string) {
				var opt map[string]any
				require.NoError(t, json.Unmarshal([]byte(js), &opt))
				series := opt["series"].([]any)
				s := series[0].(map[string]any)
				data := s["data"].([]any)
				assert.Len(t, data, 24*7)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := buildHeatmapData(tc.cells)
			tc.checks(t, string(result))
		})
	}
}

func TestHeatBands(t *testing.T) {
	pieces := heatBands([]int{0, 230, 900, 1500, 19000, 28000})
	assert.Equal(t, []echartsPiece{
		{Min: 200, Max: 499, Label: "200+"}, {Min: 500, Max: 999, Label: "500+"},
		{Min: 1000, Max: 1999, Label: "1k+"}, {Min: 2000, Max: 4999, Label: "2k+"},
		{Min: 5000, Max: 9999, Label: "5k+"}, {Min: 10000, Max: 19999, Label: "10k+"},
		{Min: 20000, Max: 49999, Label: "20k+"},
	}, pieces, "1-2-5 bands from the quietest hour with downloads to the busiest, named by their exact lower edges")
	assert.Equal(t, []echartsPiece{{Min: 1, Max: 1, Label: "1+"}, {Min: 2, Max: 4, Label: "2+"}}, heatBands([]int{1, 2}))
	assert.Equal(t, []echartsPiece{{Min: 5, Max: 9, Label: "5+"}, {Min: 10, Max: 19, Label: "10+"}}, heatBands([]int{5, 10}),
		"a value on a band edge starts that band")
	assert.Equal(t, []echartsPiece{{Min: 200, Max: 499, Label: "200+"}}, heatBands([]int{300, 0}),
		"an hour without downloads does not pull the bands down")
	assert.Equal(t, []echartsPiece{{Min: 0, Max: 0, Label: "0"}}, heatBands([]int{0, 0}), "no downloads at all")
	assert.Equal(t, []echartsPiece{{Min: 0, Max: 0, Label: "0"}}, heatBands(nil))
}

func TestCompactCount(t *testing.T) {
	for n, want := range map[int]string{0: "0", 7: "7", 999: "999", 1000: "1k", 1999: "1.9k", 20000: "20k",
		49999: "49.9k", 199999: "199.9k", 1_000_000: "1M", 1_999_999: "1.9M", 2_500_000: "2.5M"} {
		assert.Equal(t, want, compactCount(n), n)
	}
	for _, p := range heatBands([]int{1, 9_000_000}) {
		assert.LessOrEqual(t, len(p.Label), 5, "every band label is short enough for the legend column: %q", p.Label)
	}
}

func TestNextHeatStep(t *testing.T) {
	var got []int
	for s := 1; s <= 1000; s = nextHeatStep(s) {
		got = append(got, s)
	}
	assert.Equal(t, []int{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000}, got)
}

func TestTemplateParse(t *testing.T) {
	templatesFS := os.DirFS("templates")

	funcMap := templateFuncs

	tmpl, err := template.New("").Funcs(funcMap).ParseFS(templatesFS, "*.html", "partials/*.html")
	require.NoError(t, err, "templates must parse without errors")

	// verify all expected templates are present
	expectedTemplates := []string{"dashboard", "summary", "chart", "files", "nodes", "heatmap"}
	for _, name := range expectedTemplates {
		assert.NotNil(t, tmpl.Lookup(name), "template %q should be defined", name)
	}
}

func TestTemplateRender(t *testing.T) {
	templatesFS := os.DirFS("templates")

	funcMap := templateFuncs

	tmpl, err := template.New("layout.html").Funcs(funcMap).ParseFS(templatesFS, "*.html", "partials/*.html")
	require.NoError(t, err)

	data := DashboardData{
		Summaries: []SummaryData{
			{Label: "1 hour", Count: 100},
			{Label: "24 hours", Count: 500},
		},
		ChartJSON:   template.JS(`{"xAxis":{"type":"time"}}`),
		Files:       []FileStats{{Name: "file1.mp3", Count: 10, Percent: 100}},
		Nodes:       []NodeStats{{Name: "node1", Volume: 50, Percent: 100}},
		HeatmapJSON: template.JS(`{"xAxis":{"type":"category"}}`),
		Period:      "24h",
	}

	var buf bytes.Buffer
	err = tmpl.Execute(&buf, data)
	require.NoError(t, err, "layout template must render without errors")

	html := buf.String()
	assert.Contains(t, html, "RLB Stats")
	assert.Contains(t, html, "picocss")
	assert.Contains(t, html, "echarts")
	assert.Contains(t, html, "htmx")
	assert.Contains(t, html, "100")                 // summary count
	assert.Contains(t, html, "1 hour")              // summary label
	assert.Contains(t, html, "file1.mp3")           // file name
	assert.Contains(t, html, "node1")               // node name
	assert.Contains(t, html, `aria-current="true"`) // active period button
	assert.Contains(t, html, "chart-data")          // chart JSON container
	assert.Contains(t, html, "heatmap-data")        // heatmap JSON container
}

func TestBuildChartDataRows(t *testing.T) {
	candles := []store.Candle{
		{StartMinute: time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC),
			Nodes: map[string]store.Info{"all": {Volume: 10, Bytes: 2048}, "cdn": {Volume: 6, Bytes: 1024}}},
		{StartMinute: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC),
			Nodes: map[string]store.Info{"all": {Volume: 3, Bytes: 512}}},
	}

	t.Run("hourly buckets, newest first, with time of day", func(t *testing.T) {
		_, rows := buildChartData(context.Background(), candles, time.Hour, store.AllNode, time.Time{}, time.Time{}, time.UTC, nil)
		assert.Equal(t, []ChartRow{
			{Start: "2026-12-06T09:00:00Z", Label: "2026-12-06 09:00", Count: 3, HumanBytes: "512 B"},
			{Start: "2026-12-05T21:00:00Z", Label: "2026-12-05 21:00", Count: 10, HumanBytes: "2.00 KB"},
		}, rows)
	})

	t.Run("daily buckets start at midnight and show the date only", func(t *testing.T) {
		_, rows := buildChartData(context.Background(), candles, 24*time.Hour, store.AllNode, time.Time{}, time.Time{}, time.UTC, nil)
		assert.Equal(t, []ChartRow{
			{Start: "2026-12-06T00:00:00Z", Label: "2026-12-06", DateOnly: true, Count: 3, HumanBytes: "512 B"},
			{Start: "2026-12-05T00:00:00Z", Label: "2026-12-05", DateOnly: true, Count: 10, HumanBytes: "2.00 KB"},
		}, rows)
	})

	t.Run("weekly buckets start on Monday", func(t *testing.T) {
		// 5 and 6 December 2026 are a Saturday and a Sunday of the week starting Monday 30 November
		_, rows := buildChartData(context.Background(), candles, 7*24*time.Hour, store.AllNode, time.Time{}, time.Time{}, time.UTC, nil)
		assert.Equal(t, []ChartRow{{Start: "2026-11-30T00:00:00Z", Label: "2026-11-30", DateOnly: true, Count: 13,
			HumanBytes: "2.50 KB"}}, rows)
	})

	t.Run("one node's rows count that node only", func(t *testing.T) {
		_, rows := buildChartData(context.Background(), candles, time.Hour, "cdn", time.Time{}, time.Time{}, time.UTC, nil)
		require.Len(t, rows, 2)
		assert.Equal(t, 0, rows[0].Count, "the newer bucket has no cdn traffic")
		assert.Equal(t, 6, rows[1].Count)
		assert.Equal(t, "1.00 KB", rows[1].HumanBytes)
	})
}

func TestChartStep(t *testing.T) {
	day := 24 * time.Hour
	tests := []struct {
		span, want time.Duration
	}{
		{span: time.Hour, want: time.Minute},
		{span: 12 * time.Hour, want: 10 * time.Minute},
		{span: day, want: 15 * time.Minute},
		{span: 10 * day, want: 2 * time.Hour},
		{span: 30 * day, want: 6 * time.Hour},
		{span: 90 * day, want: day},
		{span: 365 * day, want: 7 * day},
		{span: 5 * 365 * day, want: 30 * day},
		{span: 50 * 365 * day, want: 30 * day},
	}
	for _, tc := range tests {
		t.Run(tc.span.String(), func(t *testing.T) {
			step := chartStep(tc.span)
			assert.Equal(t, tc.want, step)
			if tc.span <= 10*365*day {
				assert.LessOrEqual(t, int(tc.span/step), maxChartBars)
			}
		})
	}
}

func TestBucketStart(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	// 23:40 UTC on Sunday 6 December 2026 is 17:40 the same day in Chicago
	ts := time.Date(2026, 12, 6, 23, 40, 0, 0, time.UTC)
	tests := []struct {
		step time.Duration
		loc  *time.Location
		want time.Time
	}{
		{step: 15 * time.Minute, loc: time.UTC, want: time.Date(2026, 12, 6, 23, 30, 0, 0, time.UTC)},
		{step: 6 * time.Hour, loc: time.UTC, want: time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)},
		{step: 6 * time.Hour, loc: chicago, want: time.Date(2026, 12, 6, 12, 0, 0, 0, chicago)},
		{step: 24 * time.Hour, loc: time.UTC, want: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)},
		{step: 24 * time.Hour, loc: chicago, want: time.Date(2026, 12, 6, 0, 0, 0, 0, chicago)},
		{step: 7 * 24 * time.Hour, loc: time.UTC, want: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)},
		{step: 30 * 24 * time.Hour, loc: time.UTC, want: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range tests {
		t.Run(tc.step.String()+" "+tc.loc.String(), func(t *testing.T) {
			got := bucketStart(ts, tc.step, tc.loc)
			assert.True(t, tc.want.Equal(got), "want %s, got %s", tc.want, got)
		})
	}
}

func TestBucketStartClockChanges(t *testing.T) {
	load := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		require.NoError(t, err)
		return loc
	}
	amsterdam, chicago, santiago := load("Europe/Amsterdam"), load("America/Chicago"), load("America/Santiago")
	kathmandu, chatham := load("Asia/Kathmandu"), load("Pacific/Chatham")
	tests := []struct {
		name string
		t    time.Time
		step time.Duration
		want time.Time
	}{
		{name: "6h after clocks go forward, Amsterdam", t: time.Date(2026, 3, 29, 7, 30, 0, 0, amsterdam),
			step: 6 * time.Hour, want: time.Date(2026, 3, 29, 6, 0, 0, 0, amsterdam)},
		{name: "6h after clocks go forward, Chicago", t: time.Date(2026, 3, 8, 6, 30, 0, 0, chicago),
			step: 6 * time.Hour, want: time.Date(2026, 3, 8, 6, 0, 0, 0, chicago)},
		{name: "6h after clocks go back, Amsterdam", t: time.Date(2026, 10, 25, 23, 30, 0, 0, amsterdam),
			step: 6 * time.Hour, want: time.Date(2026, 10, 25, 18, 0, 0, 0, amsterdam)},
		{name: "2h after clocks go back, Chicago", t: time.Date(2026, 11, 1, 5, 10, 0, 0, chicago),
			step: 2 * time.Hour, want: time.Date(2026, 11, 1, 4, 0, 0, 0, chicago)},
		// Santiago's clocks skip from Saturday 23:59:59 to Sunday 01:00 on 6 September 2026
		{name: "week holding a skipped midnight, Sunday", t: time.Date(2026, 9, 6, 10, 0, 0, 0, santiago),
			step: 7 * 24 * time.Hour, want: time.Date(2026, 8, 31, 0, 0, 0, 0, santiago)},
		{name: "week holding a skipped midnight, Wednesday", t: time.Date(2026, 9, 2, 10, 0, 0, 0, santiago),
			step: 7 * 24 * time.Hour, want: time.Date(2026, 8, 31, 0, 0, 0, 0, santiago)},
		{name: "day whose midnight is skipped starts at 01:00", t: time.Date(2026, 9, 6, 10, 0, 0, 0, santiago),
			step: 24 * time.Hour, want: time.Date(2026, 9, 6, 1, 0, 0, 0, santiago)},
		// Chicago's clocks skip 02:00-02:59 on 8 March 2026: the 02:00 bucket starts at 03:00 CDT
		{name: "2h bucket starting in the skipped hour, Chicago", t: time.Date(2026, 3, 8, 3, 30, 0, 0, chicago),
			step: 2 * time.Hour, want: time.Date(2026, 3, 8, 8, 0, 0, 0, time.UTC)},
		{name: "12h bucket starting at a skipped midnight, Santiago", t: time.Date(2026, 9, 6, 1, 30, 0, 0, santiago),
			step: 12 * time.Hour, want: time.Date(2026, 9, 6, 1, 0, 0, 0, santiago)},
		// Amsterdam repeats 02:00-02:59 on 25 October 2026, first as CEST (00:xx UTC), then CET (01:xx UTC)
		{name: "repeated hour, first occurrence, Amsterdam", t: time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(amsterdam),
			step: time.Hour, want: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)},
		{name: "repeated hour, second occurrence, Amsterdam", t: time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC).In(amsterdam),
			step: time.Hour, want: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)},
		{name: "15m in the repeated hour, second occurrence, Amsterdam", t: time.Date(2026, 10, 25, 1, 40, 0, 0, time.UTC).In(amsterdam),
			step: 15 * time.Minute, want: time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC)},
		// Chatham's clocks jump from 02:45 +12:45 to 03:45 +13:45 on 27 September 2026
		{name: "1h bucket whose hour starts after a gap, Chatham", t: time.Date(2026, 9, 26, 14, 5, 0, 0, time.UTC).In(chatham),
			step: time.Hour, want: time.Date(2026, 9, 26, 14, 0, 0, 0, time.UTC)},
		{name: "10m in a +5:45 zone follows the local clock", t: time.Date(2026, 12, 6, 10, 3, 0, 0, kathmandu),
			step: 10 * time.Minute, want: time.Date(2026, 12, 6, 10, 0, 0, 0, kathmandu)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := bucketStart(tc.t, tc.step, tc.t.Location())
			assert.True(t, tc.want.Equal(got), "want %s, got %s", tc.want, got)
		})
	}

	t.Run("the hour repeated when clocks go back is one hourly bucket from its first occurrence", func(t *testing.T) {
		first := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)  // 01:30 CDT
		second := time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC) // 01:30 CST
		want := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)    // 01:00 CDT
		assert.True(t, want.Equal(bucketStart(first, time.Hour, chicago)))
		assert.True(t, want.Equal(bucketStart(second, time.Hour, chicago)))
	})

	t.Run("chart rows never repeat or go back in time across clock changes", func(t *testing.T) {
		// windows across the 2026 clock changes of Amsterdam, Santiago, Chicago and Chatham
		froms := []time.Time{time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 27, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)}
		for _, loc := range []*time.Location{amsterdam, chicago, santiago, kathmandu, chatham} {
			for _, step := range chartSteps[:11] {
				for _, from := range froms {
					// a candle every 5 minutes for 5 days around a clock change
					var candles []store.Candle
					for ts := from; ts.Before(from.Add(5 * 24 * time.Hour)); ts = ts.Add(5 * time.Minute) {
						require.False(t, bucketStart(ts, step, loc).After(ts), "%s step %s: %s maps to a later start", loc, step, ts)
						candles = append(candles, store.Candle{StartMinute: ts, Nodes: map[string]store.Info{"all": {Volume: 1}}})
					}
					_, rows := buildChartData(context.Background(), candles, step, store.AllNode, time.Time{}, time.Time{}, loc, nil)
					total := 0
					for i, r := range rows {
						total += r.Count
						if i > 0 {
							require.Less(t, r.Start, rows[i-1].Start, "%s step %s from %s: row %d", loc, step, from, i)
						}
					}
					require.Equal(t, len(candles), total, "%s step %s: every candle counted once", loc, step)
				}
			}
		}
	})
}

func TestBuildChartDataPartial(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	at := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, chicago) }
	candle := func(t time.Time) store.Candle {
		return store.Candle{StartMinute: t, Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Bytes: 100}}}
	}
	now := at(2026, 12, 7, 10) // a Monday
	chatham, err := time.LoadLocation("Pacific/Chatham")
	require.NoError(t, err)

	tests := []struct {
		name        string
		step        time.Duration
		loc         *time.Location // America/Chicago when nil
		from, now   time.Time
		candles     []time.Time
		wantPartial []bool // newest first
	}{
		{name: "weekly: the oldest week starts before the period, the current one is in progress",
			step: 7 * 24 * time.Hour, from: now.Add(-365 * 24 * time.Hour), now: now,
			candles:     []time.Time{now.Add(-365 * 24 * time.Hour), at(2026, 6, 10, 12), now.Add(-time.Minute)},
			wantPartial: []bool{true, false, true}},
		{name: "daily: the period starting at midnight leaves its oldest day whole",
			step: 24 * time.Hour, from: at(2026, 9, 8, 0), now: now,
			candles:     []time.Time{at(2026, 9, 8, 0), at(2026, 10, 1, 12), now.Add(-time.Minute)},
			wantPartial: []bool{true, false, false}},
		{name: "6-hourly: now on a bucket boundary leaves the newest bar whole",
			step: 6 * time.Hour, from: now.Add(-30 * 24 * time.Hour), now: at(2026, 12, 7, 12),
			candles:     []time.Time{now.Add(-30 * 24 * time.Hour), at(2026, 11, 20, 1), at(2026, 12, 7, 11)},
			wantPartial: []bool{false, false, true}},
		{name: "hourly at Chatham's fall-back: only the open bar is in progress",
			// clocks go back from 03:45 +1345 to 02:45 +1245, so now resolves to the 02:00 +1345
			// bucket while the 03:00 one is still open
			step: time.Hour, loc: chatham, now: time.Date(2026, 4, 4, 14, 5, 0, 0, time.UTC),
			candles:     []time.Time{time.Date(2026, 4, 4, 12, 50, 0, 0, time.UTC), time.Date(2026, 4, 4, 13, 20, 0, 0, time.UTC)},
			wantPartial: []bool{true, false}},
		{name: "zero from and now mark nothing",
			step: 24 * time.Hour, candles: []time.Time{at(2026, 9, 8, 10), now},
			wantPartial: []bool{false, false}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candles := make([]store.Candle, len(tc.candles))
			for i, c := range tc.candles {
				candles[i] = candle(c)
			}
			loc := tc.loc
			if loc == nil {
				loc = chicago
			}
			js, rows := buildChartData(context.Background(), candles, tc.step, store.AllNode, tc.from, tc.now, loc, nil)
			got := make([]bool, len(rows))
			for i, r := range rows {
				got[i] = r.Partial
			}
			assert.Equal(t, tc.wantPartial, got)

			var opt struct {
				Series []struct {
					Data []json.RawMessage `json:"data"`
				} `json:"series"`
			}
			require.NoError(t, json.Unmarshal([]byte(js), &opt))
			require.Len(t, opt.Series[0].Data, len(rows))
			for i, raw := range opt.Series[0].Data {
				faded := strings.Contains(string(raw), `"opacity":0.4`)
				assert.Equal(t, rows[len(rows)-1-i].Partial, faded, "bar %d", i)
			}
		})
	}

	t.Run("a bucket without bytes has no bandwidth text", func(t *testing.T) {
		candles := []store.Candle{{StartMinute: now, Nodes: map[string]store.Info{store.AllNode: {Volume: 3}}}}
		_, rows := buildChartData(context.Background(), candles, time.Hour, store.AllNode, time.Time{}, time.Time{}, chicago, nil)
		require.Len(t, rows, 1)
		assert.Empty(t, rows[0].HumanBytes)
	})
}

func TestCountryName(t *testing.T) {
	tests := []struct{ code, want string }{
		{code: "DE", want: "Germany"},
		{code: "RU", want: "Russia"},
		{code: "XK", want: "Kosovo"},
		{code: "MK", want: "North Macedonia"}, // renamed in 2019
		{code: "SZ", want: "Eswatini"},        // renamed in 2018
		{code: "ZZ", want: "ZZ"},              // not a country: shown as the code
		{code: "de", want: "de"},              // Cloudflare sends upper case; anything else is shown as given
		{code: "EU", want: "EU"},              // a grouping, not a country
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, countryName(tc.code), tc.code)
	}
	assert.Greater(t, len(countryNames), 240, "every ISO 3166-1 country is named")
}

func TestComputeNodeStatsBandwidthOnly(t *testing.T) {
	// a quiet hour with only continuing playback: bytes, no counted download
	candles := []store.Candle{{Nodes: map[string]store.Info{"all": {Bytes: 500_000}, "cdn": {Bytes: 500_000}}}}
	nodes := computeNodeStats(candles)
	require.Len(t, nodes, 1)
	assert.Equal(t, NodeStats{Name: "cdn", Bytes: 500_000, HumanBytes: "488.28 KB"}, nodes[0])
}
