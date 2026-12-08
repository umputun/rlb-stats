package web

import (
	"encoding/json"
	"html/template"
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/umputun/rlb-stats/app/store"
)

const (
	// velocityHours is how long after its first download an episode's curve is followed
	velocityHours = 7 * 24
	// velocityEpisodes is how many recent episodes the curves overlay
	velocityEpisodes = 8
	// velocityMinShare is the share of the best first-day count a file needs to count as an
	// episode release instead of a back-catalogue file first requested during the history
	velocityMinShare = 0.2
)

// validHorizons maps the velocity chart's horizon selector to hours shown
var validHorizons = map[string]int{period24h: 24, "48h": 48, defaultHorizon: velocityHours}

// defaultHorizon shows each episode's whole first week
const defaultHorizon = "7d"

// VelocityData holds the episode velocity section: curves for the chart and a row per episode
type VelocityData struct {
	Horizon   string        // selected horizon, a key of validHorizons
	ChartJSON template.JS   // pre-built ECharts line chart option
	Episodes  []EpisodeStat // newest first
}

// EpisodeStat is one episode's downloads at fixed ages, counted from its first download
type EpisodeStat struct {
	Name     string
	File     string // file name, which names the episode page
	First    string // first download as RFC 3339 in UTC, for the <time> element
	FirstLbl string // first download in the dashboard's zone (--time-zone)
	At24     int    // downloads in the first 24 hours; -1 when the episode is younger than that
	At48     int
	At7d     int
}

// episodeCurve is the download count of one file by hour since its first download
type episodeCurve struct {
	name   string
	first  time.Time
	age    time.Duration // time since first, capped at velocityHours
	hourly []int         // downloads in hour i after first, for the hours that have started
}

// computeVelocity finds recent episode releases and their hourly downloads over the first
// velocityHours after each one's first download. A file counts as a release when it was
// first downloaded at least a day after the stored history begins, so its first day is in
// the store, and its downloads reach velocityMinShare of the best such file's over the same
// first hours: a day, or the hours a younger file has had. Candles must be sorted by
// StartMinute. Files are counted on the aggregate node, where they are stored. Returns up
// to limit curves, newest first.
func computeVelocity(candles []store.Candle, now time.Time, limit int) []episodeCurve {
	if len(candles) == 0 {
		return nil
	}
	released := candles[0].StartMinute.Add(24 * time.Hour)
	curves := map[string]*episodeCurve{}
	seen := map[string]bool{}
	for _, c := range candles {
		for file, count := range c.Nodes[store.AllNode].Files {
			if !seen[file] {
				seen[file] = true
				if c.StartMinute.After(released) {
					curves[file] = &episodeCurve{name: file, first: c.StartMinute}
				}
			}
			ec, ok := curves[file]
			if !ok {
				continue
			}
			hour := int(c.StartMinute.Sub(ec.first) / time.Hour)
			if hour >= velocityHours {
				continue
			}
			for len(ec.hourly) <= hour {
				ec.hourly = append(ec.hourly, 0)
			}
			ec.hourly[hour] += count
		}
	}

	// the best release is the one with the most downloads in a complete first day; with no
	// complete day yet, the one with the most so far
	var best *episodeCurve
	for _, ec := range curves {
		ec.age = min(now.Sub(ec.first), velocityHours*time.Hour)
		// pad to the hours that have started, so a quiet hour still extends the curve
		for len(ec.hourly) < min(int(ec.age/time.Hour)+1, velocityHours) {
			ec.hourly = append(ec.hourly, 0)
		}
	}
	for _, ec := range curves {
		if best == nil || ec.dayComplete() && !best.dayComplete() ||
			ec.dayComplete() == best.dayComplete() && ec.sumHours(24) > best.sumHours(24) {
			best = ec
		}
	}
	result := make([]episodeCurve, 0, len(curves))
	for _, ec := range curves {
		// compare over the time this file has had, up to a day, so a release minutes or hours
		// old is not measured against another's longer start
		span := min(ec.age, 24*time.Hour)
		hours := int(span / time.Hour) // a full day: its 24 hours
		if span < 24*time.Hour {
			hours++ // younger: every hour it has had, the running one included
		}
		got := ec.sumHours(hours)
		if got > 0 && float64(got) >= velocityMinShare*best.sumAt(span) {
			result = append(result, *ec)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].first.Equal(result[j].first) {
			return result[i].first.After(result[j].first)
		}
		return result[i].name < result[j].name
	})
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result
}

// sumHours returns the downloads in the first hours of the curve
func (ec episodeCurve) sumHours(hours int) int {
	total := 0
	for i := 0; i < hours && i < len(ec.hourly); i++ {
		total += ec.hourly[i]
	}
	return total
}

// sumAt returns the downloads in the first span of the curve, counting the hour span ends in
// pro rata, since downloads within an hour are not stored apart
func (ec episodeCurve) sumAt(span time.Duration) float64 {
	full := int(span / time.Hour)
	total := float64(ec.sumHours(full))
	if full < len(ec.hourly) {
		total += float64(ec.hourly[full]) * float64(span%time.Hour) / float64(time.Hour)
	}
	return total
}

// dayComplete reports whether the file's first 24 hours are over
func (ec episodeCurve) dayComplete() bool { return ec.age >= 24*time.Hour }

// countAt returns the downloads in the first hours, or -1 while those hours are not over
func (ec episodeCurve) countAt(hours int) int {
	if ec.age < time.Duration(hours)*time.Hour {
		return -1
	}
	return ec.sumHours(hours)
}

// episodeName shortens a file path to the name shown in the legend and the table
func episodeName(file string) string {
	return strings.TrimSuffix(path.Base(file), path.Ext(file))
}

// echartsLineOption is the ECharts option for the velocity chart
type echartsLineOption struct {
	XAxis   echartsValueAxis `json:"xAxis"`
	YAxis   echartsAxis      `json:"yAxis"`
	Legend  echartsLegend    `json:"legend"`
	Series  []echartsLine    `json:"series"`
	Tooltip echartsTooltip   `json:"tooltip"`
	Grid    echartsGrid      `json:"grid"`
}

type echartsValueAxis struct {
	Type         string `json:"type"`
	Name         string `json:"name"`
	NameLocation string `json:"nameLocation"`
	NameGap      int    `json:"nameGap"`
	Min          int    `json:"min"`
	Max          int    `json:"max"`
	Interval     int    `json:"interval"`
}

type echartsLegend struct {
	Type string `json:"type"`
	Top  int    `json:"top"`
}

type echartsLine struct {
	Name       string      `json:"name"`
	Type       string      `json:"type"`
	ShowSymbol bool        `json:"showSymbol"`
	Data       [][]float64 `json:"data"` // [[hours since first download, cumulative downloads], ...]
}

// buildVelocityData renders curves for the chart over the first hours and as table rows
func buildVelocityData(curves []episodeCurve, horizon string, loc *time.Location) VelocityData {
	hours := validHorizons[horizon]
	interval := 6
	if hours > 48 {
		interval = 24
	}
	series := make([]echartsLine, 0, len(curves))
	stats := make([]EpisodeStat, 0, len(curves))
	for _, ec := range curves {
		// a point at the end of each hour that is over, and one at the episode's age for the
		// hour still running, so the last point is not drawn ahead of now
		data := make([][]float64, 0, min(hours, len(ec.hourly))+2)
		data = append(data, []float64{0, 0})
		total := 0
		for h := 0; h < hours && h < len(ec.hourly); h++ {
			total += ec.hourly[h]
			end := float64(h + 1)
			if age := ec.age.Hours(); age < end {
				end = math.Round(age*100) / 100
			}
			data = append(data, []float64{end, float64(total)})
		}
		series = append(series, echartsLine{Name: episodeName(ec.name), Type: seriesLine, Data: data})
		stats = append(stats, EpisodeStat{
			Name:     episodeName(ec.name),
			File:     path.Base(ec.name),
			First:    ec.first.UTC().Format(time.RFC3339),
			FirstLbl: ec.first.In(loc).Format("2006-01-02 15:04"),
			At24:     ec.countAt(24),
			At48:     ec.countAt(48),
			At7d:     ec.countAt(velocityHours),
		})
	}
	opt := echartsLineOption{
		XAxis: echartsValueAxis{Type: downloadsAxis.Type, Name: "hours since first download", NameLocation: "middle", NameGap: 28,
			Min: 0, Max: hours, Interval: interval},
		YAxis:   downloadsAxis,
		Legend:  echartsLegend{Type: "scroll", Top: 0},
		Series:  series,
		Tooltip: axisTooltip,
		Grid:    chartGrid,
	}
	b, err := json.Marshal(opt)
	if err != nil {
		b = []byte("{}")
	}
	return VelocityData{Horizon: horizon, ChartJSON: template.JS(b), Episodes: stats} //nolint:gosec // trusted server-generated JSON
}
