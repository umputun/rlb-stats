package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"path"
	"sort"
	"sync"
	"time"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
)

// RecordSource reads the request records the episode page breaks its listeners down from, as
// store.Bolt does: the counted downloads of one file under any path, oldest first, and the
// listener and end time of every counted download before a time
type RecordSource interface {
	FileDownloads(ctx context.Context, name string, fn func(store.Record) error) error
	CountedListeners(ctx context.Context, to time.Time, fn func(listener []byte, end time.Time) error) error
}

// ReleaseSource tells the title and release time of an episode file, and the episodes released
// in a period, as feed.Feed does from podcast feeds
type ReleaseSource interface {
	Episode(name string) (feed.Episode, bool)
	Releases(from, to time.Time) []feed.Episode
}

const (
	// episodeCacheTTL is how long the listener figures of an episode are reused before the
	// records are read again
	episodeCacheTTL = 10 * time.Minute
	// episodeTopRows is how many apps, devices, countries and cities the page lists
	episodeTopRows = 20
)

// EpisodeData is the page of one episode: one file name, under every path and host it was
// downloaded from
type EpisodeData struct {
	Name        string
	Title       string // the feed item's title, empty without one
	Released    string // the feed item's release time as RFC 3339 in UTC, empty without one
	ReleasedLbl string // the release time in the server's time zone, with the year
	First       string // first download as RFC 3339 in UTC, for the <time> element
	FirstLbl    string // first download in the server's time zone, with the year
	Downloads   int    // every download in the minute counts
	ChartJSON   template.JS
	Listeners   *ListenerData // nil without request records
	GeoCredit   geo.Credit    // attribution for the database that located the listeners, if any
}

// ListenerData is what the request records say about an episode's downloads
type ListenerData struct {
	Total     int    // the episode's downloads in the minute counts when the records were read
	ReadAt    string // when the records were read, in the server's time zone
	Downloads int    // counted downloads that have a request record
	Unique    int    // distinct listeners among them
	Returning int    // of those, listeners who downloaded another episode before this one
	Apps      []ShareStats
	Devices   []ShareStats
	Countries []ShareStats
	Cities    []ShareStats
}

// ShareTable is one breakdown of the listener figures, titled
type ShareTable struct {
	Title string
	Rows  []ShareStats
}

// Tables lists the breakdowns in the order the page shows them
func (l *ListenerData) Tables() []ShareTable {
	return []ShareTable{{"Apps", l.Apps}, {"Devices", l.Devices}, {"Countries", l.Countries}, {"Cities", l.Cities}}
}

// ShareStats is one row of a breakdown: a name, its downloads, and its share of them in percent
type ShareStats struct {
	Name    string
	Count   int
	Share   float64 // percent of the downloads with a record
	Percent float64 // bar width, relative to the first row
}

// errNoEpisode reports an episode name with no downloads in the minute counts
var errNoEpisode = errors.New("no downloads of this file")

// computeEpisode sums the downloads of every file whose base name is name, by day in loc, from
// candles sorted by StartMinute, with the feed item rel of the file when it has one (ok). It
// returns errNoEpisode when no file has that name.
func computeEpisode(candles []store.Candle, name string, rel feed.Episode, ok bool, loc *time.Location) (EpisodeData, error) {
	var first time.Time
	total := 0
	daily := map[time.Time]int{}
	for _, c := range candles {
		for file, count := range c.Nodes[store.AllNode].Files {
			if count <= 0 || path.Base(file) != name {
				continue
			}
			if first.IsZero() || c.StartMinute.Before(first) {
				first = c.StartMinute
			}
			t := c.StartMinute.In(loc)
			daily[dayStart(t.Year(), t.Month(), t.Day(), loc)] += count
			total += count
		}
	}
	if total == 0 {
		return EpisodeData{}, errNoEpisode
	}
	res := EpisodeData{
		Name:      name,
		First:     first.UTC().Format(time.RFC3339),
		FirstLbl:  first.In(loc).Format("2 Jan 2006 15:04"),
		Downloads: total,
	}
	var released time.Time
	if ok {
		res.Title, released = rel.Title, rel.Published
		if !released.IsZero() {
			res.Released = released.UTC().Format(time.RFC3339)
			res.ReleasedLbl = released.In(loc).Format("2 Jan 2006 15:04")
		}
	}
	res.ChartJSON = buildEpisodeChart(daily, released)
	return res, nil
}

// echartsEpisodeOption is the ECharts option of the episode chart: downloads per day as bars
// and their running total as a line on a second axis, by calendar day of the server, named
// on the axis so a viewer in another zone sees the same days
type echartsEpisodeOption struct {
	Tooltip echartsTooltip `json:"tooltip"`
	Legend  struct {
		Top int `json:"top"`
	} `json:"legend"`
	Grid   echartsGrid            `json:"grid"`
	XAxis  echartsCatAxis         `json:"xAxis"`
	YAxis  []echartsAxis          `json:"yAxis"`
	Series []echartsEpisodeSeries `json:"series"`
}

type echartsEpisodeSeries struct {
	Name       string           `json:"name"`
	Type       string           `json:"type"`
	YAxisIndex int              `json:"yAxisIndex"`
	ShowSymbol *bool            `json:"showSymbol,omitempty"`
	Data       []int            `json:"data"`
	MarkLine   *echartsMarkLine `json:"markLine,omitempty"`
}

// buildEpisodeChart turns downloads per day into the chart option, with every day from the
// first to the last, empty days included. A non-zero released marks its day when that day is
// on the chart.
func buildEpisodeChart(daily map[time.Time]int, released time.Time) template.JS {
	days := make([]time.Time, 0, len(daily))
	for d := range daily {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })
	var labels []string
	var bars, running []int
	var marks []echartsMarkPoint
	sum := 0
	if len(days) > 0 {
		loc := days[0].Location()
		var releaseDay time.Time
		if !released.IsZero() {
			r := released.In(loc)
			releaseDay = dayStart(r.Year(), r.Month(), r.Day(), loc)
		}
		// the next day is built from the calendar date, since adding 24 hours, or a day to a
		// midnight a clock change skips, can land on the same day again
		for d := days[0]; !d.After(days[len(days)-1]); d = dayStart(d.Year(), d.Month(), d.Day()+1, loc) {
			sum += daily[d]
			labels = append(labels, d.Format("2 Jan 2006"))
			if d.Equal(releaseDay) {
				marks = append(marks, echartsMarkPoint{Name: "released", XAxis: labels[len(labels)-1]})
			}
			bars = append(bars, daily[d])
			running = append(running, sum)
		}
	}
	oneDay := len(running) == 1 // a line of one point draws nothing without its symbol
	opt := echartsEpisodeOption{
		Tooltip: echartsTooltip{Trigger: "axis"},
		Grid:    echartsGrid{Left: "3%", Right: "4%", Bottom: "3%"},
		XAxis:   echartsCatAxis{Type: axisCategory, Data: labels},
		YAxis:   []echartsAxis{{Type: axisValue, Name: "per day"}, {Type: axisValue, Name: "total"}},
		Series: []echartsEpisodeSeries{
			{Name: "Downloads per day", Type: "bar", Data: bars, MarkLine: releaseMarkLine(marks, "end")}, // above the plot, clear of the bar
			{Name: "Total", Type: seriesLine, YAxisIndex: 1, ShowSymbol: &oneDay, Data: running},
		},
	}
	b, err := json.Marshal(opt)
	if err != nil {
		return ""
	}
	return template.JS(b) //nolint:gosec // trusted server-generated JSON
}

// computeListeners reads the request records of the episode name: who downloaded it, with what
// app and device, from where, and how many had downloaded another episode first. A listener
// is a keyed hash of an IP address and a user agent, so one person on two networks or two
// apps counts twice, and a returning listener on a new network counts as new.
func computeListeners(ctx context.Context, src RecordSource, name string) (*ListenerData, error) {
	firstSeen := map[string]time.Time{}
	apps, devices, countries, cities := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	res := &ListenerData{}
	err := src.FileDownloads(ctx, name, func(r store.Record) error {
		res.Downloads++
		if _, ok := firstSeen[r.Listener]; !ok { // records come oldest first
			firstSeen[r.Listener] = r.End
		}
		apps[orDefault(r.App, unrecognisedApp)]++
		devices[orDefault(r.Device, "Unknown")]++
		if r.Country != "" {
			countries[countryName(r.Country)]++
		}
		if r.City != "" && r.Country != "" {
			cities[r.City+", "+countryName(r.Country)]++
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the episode's records: %w", err)
	}
	if res.Downloads == 0 {
		return res, nil
	}
	res.Unique = len(firstSeen)
	var last time.Time
	for _, t := range firstSeen {
		if t.After(last) {
			last = t
		}
	}
	// a listener returns when one of their counted downloads ended before their first
	// download of this episode that still has a record, which makes it a download of another
	// file. pruned records move that first download later, so the count can go either way
	// for an episode older than the records kept.
	returning := map[string]bool{}
	err = src.CountedListeners(ctx, last, func(listener []byte, end time.Time) error {
		if first, ok := firstSeen[string(listener)]; ok && end.Before(first) {
			returning[string(listener)] = true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read earlier downloads: %w", err)
	}
	res.Returning = len(returning)
	res.Apps = shareRows(apps, res.Downloads)
	res.Devices = shareRows(devices, res.Downloads)
	res.Countries = shareRows(countries, res.Downloads)
	res.Cities = shareRows(cities, res.Downloads)
	return res, nil
}

// orDefault returns s, or def when s is empty
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// shareRows lists counts by count, highest first and then by name, up to episodeTopRows,
// with each one's share of total
func shareRows(counts map[string]int, total int) []ShareStats {
	rows := make([]ShareStats, 0, len(counts))
	for name, count := range counts {
		rows = append(rows, ShareStats{Name: name, Count: count, Share: 100 * float64(count) / float64(total)})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		return rows[i].Name < rows[j].Name
	})
	if len(rows) > episodeTopRows {
		kept := make([]ShareStats, episodeTopRows) // the cache keeps only the rows shown
		copy(kept, rows)
		rows = kept
	}
	for i := range rows {
		rows[i].Percent = 100 * float64(rows[i].Count) / float64(rows[0].Count)
	}
	return rows
}

// listenerCache keeps each episode's listener figures for episodeCacheTTL, and lets one
// request read the records while the others for the same episode wait for its answer
type listenerCache struct {
	mu      sync.Mutex
	entries map[string]*listenerEntry
}

type listenerEntry struct {
	done chan struct{} // closed when data and err are set
	at   time.Time
	data *ListenerData
	err  error
}

// get returns the figures of name, computing them when there are none younger than the TTL
func (c *listenerCache) get(name string, now time.Time, compute func() (*ListenerData, error)) (*ListenerData, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*listenerEntry{}
	}
	e, ok := c.entries[name]
	if ok {
		select {
		case <-e.done:
			if now.Sub(e.at) >= episodeCacheTTL || e.err != nil {
				ok = false
			}
		default: // still being computed: wait for it
		}
	}
	if !ok {
		e = &listenerEntry{done: make(chan struct{}), at: now}
		c.entries[name] = e
		c.mu.Unlock()
		e.data, e.err = compute()
		close(e.done)
		return e.data, e.err
	}
	c.mu.Unlock()
	<-e.done
	return e.data, e.err
}

// episodeListenersTimeout bounds one read of an episode's records; the read does not stop
// when the request that started it goes away, since other requests may be waiting for it
const episodeListenersTimeout = time.Minute

// episodePage renders the page of one episode, named by its file name in ?file= (GET /episode)
func (s *Server) episodePage(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("file")
	if name == "" || name != path.Base(name) || name == "." || name == ".." {
		http.Error(w, "file must be a file name, without a path", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	oldest, _, err := s.Engine.TimeRange(ctx)
	if err != nil {
		log.Printf("[WARN] episode %q: can't get time range, %s", name, err)
		http.Error(w, "failed to load episode data", http.StatusInternalServerError)
		return
	}
	candles, err := s.Engine.Load(ctx, oldest, now)
	if err != nil {
		log.Printf("[WARN] episode %q: can't load candles, %s", name, err)
		http.Error(w, "failed to load episode data", http.StatusInternalServerError)
		return
	}
	var rel feed.Episode
	var inFeed bool
	if s.Releases != nil {
		rel, inFeed = s.Releases.Episode(name)
	}
	data, err := computeEpisode(candles, name, rel, inFeed, time.Local)
	if errors.Is(err, errNoEpisode) {
		http.Error(w, "no downloads of this file", http.StatusNotFound)
		return
	}
	data.GeoCredit = s.GeoCredit
	if s.Records != nil {
		total := data.Downloads
		listeners, lerr := s.listeners.get(name, now, func() (*ListenerData, error) {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), episodeListenersTimeout)
			defer cancel()
			l, err := computeListeners(lctx, s.Records, name)
			if l != nil {
				// the figures are kept for a while, so they are compared with the total they were read with
				l.Total, l.ReadAt = total, now.In(time.Local).Format("15:04")
			}
			return l, err
		})
		if lerr != nil {
			log.Printf("[WARN] episode %q: can't read listeners, %s", name, lerr)
		}
		data.Listeners = listeners
	}
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "episode.html", data); err != nil {
		log.Printf("[WARN] failed to render episode %q, %s", name, err)
		http.Error(w, "failed to render episode", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}
