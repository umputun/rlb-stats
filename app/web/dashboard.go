package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
)

// DashboardData holds all data needed to render the dashboard page
type DashboardData struct {
	Summaries   []SummaryData  // 5 entries: 1h, 24h, 1w, 1m, all-time
	ChartJSON   template.JS    // pre-built ECharts bar chart option
	ChartRows   []ChartRow     // the histogram's buckets, newest first, for the table beside the chart
	Files       []FileStats    // top files, across all nodes
	Nodes       []NodeStats    // nodes in the period sorted by volume; empty when the store has one node
	Countries   []CountryStats // top countries across all nodes, nginx tail mode only
	GeoCredit   geo.Credit     // attribution for the database that located the countries, if any
	Apps        AppsData       // top apps across all nodes, nginx tail mode only
	CountryMap  CountryMap     // downloads per country on a world map, with all of the period's countries
	Cities      *CityData      // top cities with the map's points, nginx tail mode only; nil without records
	HeatmapJSON template.JS    // pre-built ECharts heatmap option
	Period      string         // currently selected period
	TimeZone    string         // name of the zone every day, hour and time on the page is in
	Velocity    VelocityData   // recent episodes' downloads since release, independent of the period
	Stream      StreamData     // recent live stream broadcasts, independent of the period and node
	Node        string         // selected node, empty for the aggregate of all nodes
	NodeNames   []string       // nodes to offer in the selector; empty when the store has one node
}

// SummaryData holds a period label, total download count and total bytes transferred.
// Bytes is zero on candles stored before nginx tail mode, so the number is only ever
// non-zero for data collected via nginx tail mode.
type SummaryData struct {
	Label      string
	Count      int
	Bytes      int64
	HumanBytes string // humanised Bytes for direct template use
}

// ChartRow is one bucket of the downloads histogram, listed in the table beside the chart
type ChartRow struct {
	Start      string // bucket start as RFC 3339 in UTC, for the <time> element
	Label      string // bucket start in the dashboard's zone (--time-zone), with the zone's abbreviation when a clock change repeats it
	DateOnly   bool   // buckets of a day or longer show the date without the time; kept for overridden templates
	Partial    bool   // the bucket reaches past either end of the period, so it counts only part of it
	Count      int
	HumanBytes string // empty when the bucket has no byte count, as RLB inserts carry none
}

// FileStats holds a filename with its count and percent of max for CSS bar widths.
// Bytes-per-file is intentionally absent: see computeTopFiles for why a per-file
// bandwidth figure would be an estimate, not a measurement.
type FileStats struct {
	Name    string
	Count   int
	Percent int // 0-100, relative to the top file
}

// NodeStats holds a node name with its volume, bytes, and percent of max
type NodeStats struct {
	Name       string
	Volume     int
	Bytes      int64
	HumanBytes string
	Percent    int // 0-100, relative to the top node
}

// CountryStats holds a country code and name with its download count and percent of max
type CountryStats struct {
	Code    string
	Name    string // English name, or the code when it is not a known country
	Count   int
	Percent int // 0-100, relative to the top country
}

// AppsData is the Top Apps panel: the apps with the most downloads in the period, and how
// many of the period's downloads have an app at all, since minutes stored before apps were
// counted and RLB inserts have none
type AppsData struct {
	Rows      []AppStats
	WithApp   int // downloads in the period counted under an app, the unrecognised included
	Downloads int // all downloads in the period
}

// unrecognisedApp names the downloads whose user agent the app list does not know
const unrecognisedApp = "Unrecognised"

// AppStats holds an app name with its download count, its share of the downloads with an
// app, and its percent of the top app for the bar width
type AppStats struct {
	Name    string // app name from the user-agents list, or "Unrecognised"
	Count   int
	Share   string // e.g. "41.2%"
	Percent int    // 0-100, relative to the top app
}

// HeatmapCell holds a single cell in the 24x7 heatmap grid
type HeatmapCell struct {
	Hour    int
	Weekday int // 0=Monday, 6=Sunday
	Value   int
}

// firstIndexSince returns the index of the first candle at or after from,
// assuming candles are sorted ascending by StartMinute (bolt key order).
// callers subslice candles[idx:] to view a trailing window without copying.
func firstIndexSince(candles []store.Candle, from time.Time) int {
	return sort.Search(len(candles), func(i int) bool {
		return !candles[i].StartMinute.Before(from)
	})
}

// computeSummary sums Volume and Bytes of the named node (store.AllNode for the aggregate)
// across candles. Bytes is reported alongside Count so the summary cards can show both
// without a second pass over candles.
func computeSummary(candles []store.Candle, node string) (count int, bytesSum int64) {
	for _, c := range candles {
		if info, ok := c.Nodes[node]; ok {
			count += info.Volume
			bytesSum += info.Bytes
		}
	}
	return count, bytesSum
}

// humanBytes formats a byte count with units up to EB using 1024 as the divisor.
// Zero returns "0 B" so templates don't need a nil check. Small values keep three
// significant figures where it reads naturally; larger units use one decimal place.
func humanBytes(n int64) string {
	if n < 0 {
		return "0 B"
	}
	const unit = 1024
	if n < unit {
		return formatBytes(float64(n), "B", 0)
	}
	div, exp := int64(unit), 0
	for size := n / unit; size >= unit; size /= unit {
		div *= unit
		exp++
	}
	units := []string{"KB", "MB", "GB", "TB", "PB", "EB"}
	if exp >= len(units) {
		exp = len(units) - 1
	}
	return formatBytes(float64(n)/float64(div), units[exp], 2)
}

// formatBytes handles the "do we need a decimal point" bit of humanBytes so a 0-decimal
// unit (B) and a 2-decimal unit (MB) share one call site.
func formatBytes(v float64, unit string, decimals int) string {
	if decimals == 0 {
		return fmt.Sprintf("%d %s", int64(v), unit)
	}
	return fmt.Sprintf("%.*f %s", decimals, v, unit)
}

// computeTopFiles aggregates file download counts from the "all" node across candles,
// sorts descending, and returns top N with percent-of-max for CSS bar widths. Per-file
// bytes is intentionally NOT computed here: the storage keeps bytes per-candle and
// Files only as counts, so a per-file bandwidth figure would be a proportional estimate
// and misleading (one 100 MB download and one 1 KB range in the same minute would show
// as ~50 MB each). Per-file bandwidth needs a per-file bytes map on Info; left for a
// follow-up PR. Per-vhost and total bandwidth stay exact.
func computeTopFiles(candles []store.Candle, limit int) []FileStats {
	return topByKey(candles, limit,
		func(info store.Info) map[string]int { return info.Files },
		func(key string, count, percent int) FileStats {
			return FileStats{Name: key, Count: count, Percent: percent}
		},
	)
}

// computeTopCountries sums per-country download counts from the "all" node across
// candles. Empty country codes are already dropped at parse time, so no further
// filtering is needed here.
func computeTopCountries(candles []store.Candle, limit int) []CountryStats {
	return topByKey(candles, limit,
		func(info store.Info) map[string]int { return info.Countries },
		func(key string, count, percent int) CountryStats {
			return CountryStats{Code: key, Name: countryName(key), Count: count, Percent: percent}
		},
	)
}

// computeTopApps sums per-app download counts from the "all" node across candles and
// returns the top limit apps, with the totals the panel's note compares
func computeTopApps(candles []store.Candle, limit int) AppsData {
	var data AppsData
	for _, c := range candles {
		if info, ok := c.Nodes[store.AllNode]; ok {
			data.Downloads += info.Volume
			for _, n := range info.Apps {
				data.WithApp += n
			}
		}
	}
	data.Rows = topByKey(candles, limit,
		func(info store.Info) map[string]int { return info.Apps },
		func(key string, count, percent int) AppStats {
			name := key
			if key == store.UnknownApp {
				name = unrecognisedApp
			}
			return AppStats{Name: name, Count: count, Percent: percent,
				Share: fmt.Sprintf("%.1f%%", float64(count)*100/float64(data.WithApp))}
		},
	)
	return data
}

// countryName returns the English name of an ISO 3166-1 alpha-2 code, or the code itself
// when it names no known country
func countryName(code string) string {
	if name, ok := countryNames[code]; ok {
		return name
	}
	return code
}

// topByKey is the shared body of computeTopFiles, computeTopCountries and computeTopApps.
// getMap picks which map to count by (Files, Countries or Apps); build turns a key, count, percent triple
// into the typed row the UI wants.
func topByKey[T any](
	candles []store.Candle,
	limit int,
	getMap func(store.Info) map[string]int,
	build func(key string, count, percent int) T,
) []T {
	counts := map[string]int{}
	for _, c := range candles {
		if info, ok := c.Nodes[store.AllNode]; ok {
			for k, v := range getMap(info) {
				counts[k] += v
			}
		}
	}

	type kv struct {
		key   string
		count int
	}
	rows := make([]kv, 0, len(counts))
	for k, c := range counts {
		rows = append(rows, kv{k, c})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].count != rows[j].count {
			return rows[i].count > rows[j].count
		}
		return rows[i].key < rows[j].key
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}

	result := make([]T, len(rows))
	maxCount := 0
	if len(rows) > 0 {
		maxCount = rows[0].count
	}
	for i, r := range rows {
		pct := 0
		if maxCount > 0 {
			pct = r.count * 100 / maxCount
		}
		result[i] = build(r.key, r.count, pct)
	}
	return result
}

// computeNodeStats sums per-node Volume and Bytes (excluding "all"), sorts descending,
// and computes percent-of-max. Per-node Bytes was added for nginx tail mode: with nginx
// vhosts as nodes (radio-t.com, cdn.radio-t.com), per-vhost bandwidth is useful.
func computeNodeStats(candles []store.Candle) []NodeStats {
	volumes := map[string]int{}
	bytesPerNode := map[string]int64{}
	for _, c := range candles {
		for name, info := range c.Nodes {
			if name == store.AllNode {
				continue
			}
			volumes[name] += info.Volume
			bytesPerNode[name] += info.Bytes
		}
	}

	nodes := make([]NodeStats, 0, len(volumes))
	for name, vol := range volumes {
		nodes = append(nodes, NodeStats{
			Name:       name,
			Volume:     vol,
			Bytes:      bytesPerNode[name],
			HumanBytes: humanBytes(bytesPerNode[name]),
		})
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Volume != nodes[j].Volume {
			return nodes[i].Volume > nodes[j].Volume
		}
		return nodes[i].Name < nodes[j].Name
	})

	// a period can hold nodes with bandwidth and no download: requests that continue a counted
	// download or stay below the threshold
	if len(nodes) > 0 && nodes[0].Volume > 0 {
		maxVol := nodes[0].Volume
		for i := range nodes {
			nodes[i].Percent = nodes[i].Volume * 100 / maxVol
		}
	}

	return nodes
}

// computeHeatmap buckets candle data by (hour, weekday) of StartMinute in loc,
// sums Volume of the named node (store.AllNode for the aggregate) into a 24x7 grid.
// Weekday: 0=Monday, 6=Sunday
func computeHeatmap(candles []store.Candle, node string, loc *time.Location) []HeatmapCell {
	var grid [24][7]int

	for _, c := range candles {
		t := c.StartMinute.In(loc)
		hour := t.Hour()
		wd := int(t.Weekday()) // Sunday=0, Monday=1, ..., Saturday=6
		// convert to Monday=0 ... Sunday=6
		wd = (wd + 6) % 7

		if info, ok := c.Nodes[node]; ok {
			grid[hour][wd] += info.Volume
		}
	}

	cells := make([]HeatmapCell, 0, 24*7)
	for h := range 24 {
		for d := range 7 {
			cells = append(cells, HeatmapCell{Hour: h, Weekday: d, Value: grid[h][d]})
		}
	}
	return cells
}

// chartGrid, downloadsAxis and axisTooltip are shared by the dashboard's charts
var (
	chartGrid     = echartsGrid{Left: "10%", Right: "5%", Bottom: "15%"}
	downloadsAxis = echartsAxis{Type: axisValue, Name: "Downloads"}
	axisTooltip   = echartsTooltip{Trigger: "axis"}
)

// ECharts axis and series types the charts share
const (
	axisTime     = "time"
	axisValue    = "value"
	axisCategory = "category"
	seriesLine   = "line"
)

// echartsBarOption is the ECharts option structure for a bar chart
type echartsBarOption struct {
	UseUTC  bool           `json:"useUTC"` // the times are wall times of the dashboard's zone, see wallMillis
	XAxis   echartsAxis    `json:"xAxis"`
	YAxis   echartsAxis    `json:"yAxis"`
	Series  []echartsBar   `json:"series"`
	Tooltip echartsTooltip `json:"tooltip"`
	Grid    echartsGrid    `json:"grid"`
}

type echartsAxis struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	Min  any    `json:"min,omitempty"` // a bound in the axis's units; ECharts picks one when nil
	Max  any    `json:"max,omitempty"`
}

type echartsBar struct {
	Type     string           `json:"type"`
	Data     []any            `json:"data"` // [timestamp_ms, count] per bar, or an echartsBarItem for a partial one
	MarkLine *echartsMarkLine `json:"markLine,omitempty"`
}

// echartsMarkLine draws vertical dashed lines across a chart, one per data point, labelled with
// the point's name
type echartsMarkLine struct {
	Symbol    []string            `json:"symbol"`
	Silent    bool                `json:"silent"`
	Label     echartsMarkLabel    `json:"label"`
	Emphasis  echartsMarkEmphasis `json:"emphasis"`
	LineStyle echartsLineStyle    `json:"lineStyle"`
	Data      []echartsMarkPoint  `json:"data"`
}

type echartsMarkLabel struct {
	Show      bool   `json:"show"`
	Formatter string `json:"formatter"`
	Position  string `json:"position"`
}

type echartsMarkEmphasis struct {
	Label echartsMarkLabel `json:"label"`
}

type echartsLineStyle struct {
	Type  string `json:"type"`
	Color string `json:"color"`
}

type echartsMarkPoint struct {
	Name  string `json:"name"`
	XAxis any    `json:"xAxis"` // a timestamp in ms on a time axis, a label on a category axis
}

// maxLabelledReleases is the most release lines a chart labels; with more, a line shows its
// label on hover only
const maxLabelledReleases = 10

// releaseMarkLine marks the points on a chart in grey, which shows over the bars, labelled at
// the label position while there are few of them; nil for none
func releaseMarkLine(points []echartsMarkPoint, position string) *echartsMarkLine {
	if len(points) == 0 {
		return nil
	}
	label := echartsMarkLabel{Show: len(points) <= maxLabelledReleases, Formatter: "{b}", Position: position}
	hover := label
	hover.Show = true
	return &echartsMarkLine{
		Symbol:    []string{"none", "none"},
		Label:     label,
		Emphasis:  echartsMarkEmphasis{Label: hover},
		LineStyle: echartsLineStyle{Type: "dashed", Color: "#888"},
		Data:      points,
	}
}

// echartsBarItem is a bar with its own style, used to fade a bar that counts part of its period
type echartsBarItem struct {
	Value     []any            `json:"value"` // [timestamp_ms, count]
	ItemStyle echartsItemStyle `json:"itemStyle"`
}

type echartsItemStyle struct {
	Opacity float64 `json:"opacity"`
}

// partialBarOpacity fades the bars that count only part of their period
const partialBarOpacity = 0.4

type echartsTooltip struct {
	Trigger string `json:"trigger"`
}

type echartsGrid struct {
	Left   string `json:"left"`
	Right  string `json:"right"`
	Bottom string `json:"bottom"`
}

// echartsHeatmapOption is the ECharts option structure for a heatmap
type echartsHeatmapOption struct {
	XAxis     echartsCatAxis      `json:"xAxis"`
	YAxis     echartsCatAxis      `json:"yAxis"`
	VisualMap echartsPiecewiseMap `json:"visualMap"`
	Series    []echartsHeatmap    `json:"series"`
	Tooltip   echartsTooltip      `json:"tooltip"`
	Grid      echartsGrid         `json:"grid"`
}

type echartsCatAxis struct {
	Type string   `json:"type"`
	Data []string `json:"data"`
}

type echartsHeatmap struct {
	Type string  `json:"type"`
	Data [][]int `json:"data"` // [[hour, weekday, value], ...]
}

// chartSteps are the histogram bucket widths, smallest first. Each divides the next or a
// day, so buckets start on round clock times; a step of 30 days or more means a calendar month.
var chartSteps = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour,
	24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour,
}

// maxChartBars is how many whole buckets the histogram shows for a period at most; a
// bucket cut by each end of the window can add one partial bar
const maxChartBars = 120

// chartStep picks the smallest bucket width from chartSteps that covers span in at most
// maxChartBars buckets, falling back to a calendar month for spans longer than ten years
func chartStep(span time.Duration) time.Duration {
	for _, step := range chartSteps {
		if span <= step*maxChartBars {
			return step
		}
	}
	return chartSteps[len(chartSteps)-1]
}

// bucketStart returns the start of the step-wide bucket holding t, in loc. Steps under an
// hour count from the hour, hourly steps from midnight by the wall clock, a day starts at
// midnight, a week on Monday and a step of 30 days or more is the calendar month. Calendar
// alignment keeps every bar of a weekly or monthly chart the same kind of period, so a
// weekly release cycle shows as one bar per week instead of alternating long and short bars.
// On a day the clocks change, wall-clock alignment keeps buckets on round hours: a bucket
// whose start the clocks skip begins when they resume, and the hour repeated when clocks
// go back falls into a bucket starting at its first occurrence.
func bucketStart(t time.Time, step time.Duration, loc *time.Location) time.Time {
	t = t.In(loc)
	y, m, d := t.Date()
	switch {
	case step >= 30*24*time.Hour:
		return dayStart(y, m, 1, loc)
	case step >= 7*24*time.Hour:
		// the weekday of the date at noon, which every day has, unlike midnight in a zone
		// whose clocks skip it
		back := (int(time.Date(y, m, d, 12, 0, 0, 0, loc).Weekday()) + 6) % 7
		return dayStart(y, m, d-back, loc)
	case step >= 24*time.Hour:
		return dayStart(y, m, d, loc)
	case step >= time.Hour:
		hours := int(step / time.Hour)
		return wallHour(y, m, d, t.Hour()/hours*hours, loc)
	default:
		// subtract the wall-clock minutes past the step instead of resolving a wall time,
		// which is ambiguous in the repeated hour and off the hour in zones with :30 and
		// :45 offsets if done by Truncate on UTC
		past := time.Duration(t.Minute()%int(step/time.Minute))*time.Minute +
			time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond())
		return t.Add(-past)
	}
}

// wallHour returns the first instant whose wall clock in loc reads hour:00 on the date. When
// the clocks skip that hour it returns the first instant after the gap, and when they repeat
// it the earlier of the two.
func wallHour(y int, m time.Month, d, hour int, loc *time.Location) time.Time {
	start := time.Date(y, m, d, hour, 0, 0, 0, loc)
	if earlier := start.Add(-time.Hour); earlier.Day() == start.Day() && earlier.Hour() == start.Hour() &&
		earlier.Minute() == start.Minute() {
		return earlier
	}
	for start.Day() != d || start.Hour() < hour {
		start = start.Add(15 * time.Minute)
	}
	// a gap that ends past hour:00 (Chatham's clocks jump from 02:45 to 03:45) can resolve to
	// a later hour; step back to the first quarter hour of the wanted hour that exists
	for start.Hour() > hour {
		prev := start.Add(-15 * time.Minute)
		if prev.Day() != d || prev.Hour() < hour {
			break
		}
		start = prev
	}
	return start
}

// dayStart returns the first instant of the date in loc: midnight, or the first quarter
// hour after a clock change that skips midnight. d may fall outside the month, as
// time.Date allows.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	date := time.Date(y, m, d, 12, 0, 0, 0, loc) // noon names the date even when d is out of range
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	for start.Day() != date.Day() {
		start = start.Add(15 * time.Minute)
	}
	return start
}

// buildChartData sums the Volume and Bytes of the named node (store.AllNode for the
// aggregate) into step-wide buckets aligned by bucketStart in loc and marshals them into an
// ECharts bar chart option as JSON. It also returns the same buckets as table rows, newest
// first. Buckets without candles are left out. candles must be sorted by StartMinute, as
// store.Engine returns them, and lie in the period from..now. A bucket starting before from
// counts only the part of it inside the period, and the bucket holding now is still in
// progress: both are marked partial, faded in the chart and labelled in the table. A zero
// from or now leaves that end unmarked. Releases, oldest first, are lines at the start of the
// bucket each falls in, named by title or, without one, by file, one line per bucket. empty input still yields a valid
// option with an empty series; only a marshal failure falls back to "{}".
func buildChartData(ctx context.Context, candles []store.Candle, step time.Duration, node string,
	from, now time.Time, loc *time.Location, releases []feed.Episode) (template.JS, []ChartRow) {
	var buckets []chartBucket
	for _, c := range candles {
		start := bucketStart(c.StartMinute, step, loc)
		if len(buckets) > 0 && start.Before(buckets[len(buckets)-1].start) {
			// a clock change off the hour (Pacific/Chatham) can map a later candle to an earlier
			// wall-clock hour; keep it in the open bucket so bars never go back in time
			start = buckets[len(buckets)-1].start
		}
		if len(buckets) == 0 || !buckets[len(buckets)-1].start.Equal(start) {
			if ctx.Err() != nil {
				break
			}
			buckets = append(buckets, chartBucket{start: start, first: c.StartMinute})
		}
		info := c.Nodes[node]
		buckets[len(buckets)-1].volume += info.Volume
		buckets[len(buckets)-1].bytes += info.Bytes
	}

	dateOnly := step >= 24*time.Hour
	layout := "2006-01-02 15:04"
	if dateOnly {
		layout = "2006-01-02"
	}
	var current time.Time // start of the bucket holding now, which is still in progress
	if !now.IsZero() {
		current = bucketStart(now, step, loc)
	}
	type chartBar struct {
		x       int64
		volume  int
		partial bool
	}
	bars := map[int64]*chartBar{} // by wall time: the hour a clock goes back gives two buckets each
	rows := make([]ChartRow, len(buckets))
	labels := map[string]int{}
	for i, b := range buckets {
		// every candle is at or before now, so only the newest bucket can hold now; comparing
		// the others too would mark a finished bucket that a clock change put after current
		inProgress := i == len(buckets)-1 && !current.IsZero() && !b.start.Before(current)
		partial := (!from.IsZero() && b.start.Before(from)) || inProgress
		// the chart draws wall times, so the buckets of a repeated hour share the bar of their
		// wall time there; the table keeps them apart
		x := wallMillis(b.start, loc)
		if bar, ok := bars[x]; ok {
			bar.volume += b.volume
			bar.partial = bar.partial || partial
		} else {
			bars[x] = &chartBar{x: x, volume: b.volume, partial: partial}
		}
		row := ChartRow{
			Start:    b.start.UTC().Format(time.RFC3339),
			Label:    b.start.Format(layout),
			DateOnly: dateOnly,
			Partial:  partial,
			Count:    b.volume,
		}
		if b.bytes > 0 {
			row.HumanBytes = humanBytes(b.bytes)
		}
		rows[len(buckets)-1-i] = row
		labels[row.Label]++
	}
	for i := range rows { // a label the repeated hour of a clock change gives two buckets
		if labels[rows[i].Label] > 1 {
			start, _ := time.Parse(time.RFC3339, rows[i].Start)
			rows[i].Label += " " + start.In(loc).Format("MST")
		}
	}
	merged := make([]*chartBar, 0, len(bars))
	for _, bar := range bars {
		merged = append(merged, bar)
	}
	slices.SortFunc(merged, func(a, b *chartBar) int { return cmp.Compare(a.x, b.x) })
	data := make([]any, 0, len(merged))
	for _, m := range merged {
		point := []any{m.x, m.volume}
		if m.partial {
			data = append(data, echartsBarItem{Value: point, ItemStyle: echartsItemStyle{Opacity: partialBarOpacity}})
			continue
		}
		data = append(data, point)
	}

	marks, xAxis := releaseLines(releases, buckets, step, loc)
	opt := echartsBarOption{
		UseUTC:  true,
		XAxis:   xAxis,
		YAxis:   downloadsAxis,
		Series:  []echartsBar{{Type: "bar", Data: data, MarkLine: releaseMarkLine(marks, "insideEndTop")}},
		Tooltip: axisTooltip,
		Grid:    chartGrid,
	}

	b, err := json.Marshal(opt)
	if err != nil {
		return template.JS("{}"), rows
	}
	return template.JS(b), rows //nolint:gosec // trusted server-generated JSON
}

// heatBands are the colour bands of the Peak Hours cells: 1, 2 and 5 of each power of ten,
// from the band of the quietest hour with downloads up to the busiest. A release day's
// hours can count a hundred times the rest of the week, and on a linear scale all those other
// hours would share the palest colour; with these bands an hour of 300 and one of 900 still
// differ. An hour without downloads is in no band and is drawn as out of range.
func heatBands(values []int) []echartsPiece {
	lo, hi := 0, 0
	for _, v := range values {
		if v > 0 && (lo == 0 || v < lo) {
			lo = v
		}
		hi = max(hi, v)
	}
	if hi == 0 {
		return []echartsPiece{{Min: 0, Max: 0, Label: "0"}}
	}
	step := 1
	for next := nextHeatStep(step); next <= lo; next = nextHeatStep(step) {
		step = next
	}
	var pieces []echartsPiece
	for ; step <= hi; step = nextHeatStep(step) {
		// a band is named by its lower edge, which is always round, so the label is exact and
		// short enough for the column beside the heatmap; the next band's edge closes it
		pieces = append(pieces, echartsPiece{Min: step, Max: nextHeatStep(step) - 1, Label: compactCount(step) + "+"})
	}
	return pieces
}

// compactCount writes n with a k or M for thousands and millions, cut to one decimal
func compactCount(n int) string {
	unit, suffix := 1, ""
	switch {
	case n >= 1_000_000:
		unit, suffix = 1_000_000, "M"
	case n >= 1000:
		unit, suffix = 1000, "k"
	}
	tenths := n * 10 / unit
	if tenths%10 == 0 {
		return strconv.Itoa(tenths/10) + suffix
	}
	return strconv.Itoa(tenths/10) + "." + strconv.Itoa(tenths%10) + suffix
}

// nextHeatStep returns the band edge after step in the sequence 1, 2, 5, 10, 20, 50, ...
func nextHeatStep(step int) int {
	scale := 1
	for step >= 10*scale {
		scale *= 10
	}
	switch step / scale {
	case 1:
		return 2 * scale
	case 2:
		return 5 * scale
	default:
		return 10 * scale
	}
}

// buildHeatmapData marshals HeatmapCell slice into ECharts heatmap option JSON
func buildHeatmapData(cells []HeatmapCell) template.JS {
	hours := make([]string, 24)
	for h := range 24 {
		hours[h] = fmt.Sprintf("%02d:00", h)
	}
	weekdays := []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

	data := make([][]int, 0, len(cells))
	values := make([]int, 0, len(cells))
	for _, c := range cells {
		data = append(data, []int{c.Hour, c.Weekday, c.Value})
		values = append(values, c.Value)
	}

	opt := echartsHeatmapOption{
		XAxis: echartsCatAxis{Type: axisCategory, Data: hours},
		YAxis: echartsCatAxis{Type: axisCategory, Data: weekdays},
		// the bands stand in a column right of the grid: ECharts does not wrap a row of them,
		// and a row of seven is wider than a phone
		VisualMap: echartsPiecewiseMap{Type: "piecewise", Pieces: heatBands(values), Right: "0", Top: "middle"},
		Series:    []echartsHeatmap{{Type: "heatmap", Data: data}},
		Tooltip:   echartsTooltip{Trigger: "item"},
		Grid:      echartsGrid{Left: chartGrid.Left, Right: "130", Bottom: chartGrid.Bottom},
	}

	b, err := json.Marshal(opt)
	if err != nil {
		return template.JS("{}")
	}
	return template.JS(b) //nolint:gosec // trusted server-generated JSON
}

// chartBucket is one bar of the download history
type chartBucket struct {
	start  time.Time
	first  time.Time // the first candle in it
	volume int
	bytes  int64
}

// releaseLines places the releases, oldest first, on the bars: each at the start of the bucket
// it falls in, named by title or, without one, by file, one line per bucket. It returns the
// time axis, reaching out to a line before the first bar or after the last, as ECharts drops a
// line outside the span of the bars.
func releaseLines(releases []feed.Episode, buckets []chartBucket, step time.Duration, loc *time.Location) ([]echartsMarkPoint, echartsAxis) {
	marks := make([]echartsMarkPoint, 0, len(releases))
	xAxis := echartsAxis{Type: axisTime}
	var minAt, maxAt int64
	for _, r := range releases {
		at := bucketStart(r.Published, step, loc)
		// like a candle, a release after a bucket's first candle is never put in an earlier bucket
		i := sort.Search(len(buckets), func(i int) bool { return buckets[i].first.After(r.Published) }) - 1
		if i >= 0 && at.Before(buckets[i].start) {
			at = buckets[i].start
		}
		ms := wallMillis(at, loc) // the chart's x axis is wall times of the zone
		if len(buckets) == 0 || ms < wallMillis(buckets[0].start, loc) {
			if xAxis.Min == nil || ms < minAt {
				minAt, xAxis.Min = ms, ms
			}
		}
		if len(buckets) == 0 || ms > wallMillis(buckets[len(buckets)-1].start, loc) {
			if xAxis.Max == nil || ms > maxAt {
				maxAt, xAxis.Max = ms, ms
			}
		}
		name := cmp.Or(r.Title, r.File)
		if n := len(marks); n > 0 && marks[n-1].XAxis == ms {
			marks[n-1].Name += ", " + name // one line for the releases of one bar, as lines there would overlap
			continue
		}
		marks = append(marks, echartsMarkPoint{Name: name, XAxis: ms})
	}
	return marks, xAxis
}

// wallMillis returns t as milliseconds of the wall clock in loc read as UTC. ECharts draws a
// time axis in the viewer's zone or in UTC only, so the charts are given wall times of the
// dashboard's zone and told to use UTC, which shows every viewer the same hours.
func wallMillis(t time.Time, loc *time.Location) int64 {
	_, offset := t.In(loc).Zone()
	return t.UnixMilli() + int64(offset)*1000
}
