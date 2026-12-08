package web

import (
	"cmp"
	"context"
	"encoding/json"
	"html/template"
	"slices"
	"time"

	"github.com/umputun/rlb-stats/app/store"
)

// SessionSource lists the live stream's listening sessions that ended in [from, to), as
// store.Bolt does
type SessionSource interface {
	Sessions(ctx context.Context, from, to time.Time, fn func(store.Record) error) error
}

const (
	streamLookback   = 10 * 7 * 24 * time.Hour // how far back the Live Stream section looks for broadcasts
	streamBroadcasts = 8                       // broadcasts listed, newest first
	broadcastGap     = 30 * time.Minute        // a pause with nobody connected this long ends a broadcast
)

// StreamData is the Live Stream section: recent broadcasts and the listeners of the newest one
type StreamData struct {
	Broadcasts []BroadcastStat // newest first
	ChartJSON  template.JS     // listeners connected in each minute of the newest broadcast
	Untimed    int             // sessions logged without $request_time, which cannot be placed in time
}

// BroadcastStat is one broadcast: a run of listening sessions with no pause of broadcastGap
// or more between them
type BroadcastStat struct {
	Start      string // first connection, RFC 3339 in UTC for the <time> element
	StartLbl   string // first connection in the dashboard's zone (--time-zone)
	End        string // last disconnection, RFC 3339 in UTC
	EndLbl     string
	Peak       int // most distinct listeners connected at once
	Listeners  int // distinct listeners, by the keyed hash of IP and user agent
	AvgMinutes int // average session length
}

// session is one listener's connection to the stream
type session struct {
	start, end time.Time
	listener   string
}

// computeStream reads the sessions of the last streamLookback and groups them into
// broadcasts. A listener still connected has no session yet: nginx logs the request when it
// ends, so a broadcast on air shows only those who have left. keep is how long records are
// kept, 0 for ever; a shorter one than streamLookback moves the edge where a broadcast can
// be cut.
func computeStream(ctx context.Context, src SessionSource, now time.Time, keep time.Duration, loc *time.Location) (StreamData, error) {
	var sessions []session
	untimed := 0
	from := now.Add(-streamLookback)
	err := src.Sessions(ctx, from, now.Add(time.Nanosecond), func(r store.Record) error {
		if !r.Timed {
			untimed++
			return nil
		}
		if r.Duration <= 0 {
			return nil // a request that ended as it started, no listening
		}
		sessions = append(sessions, session{start: r.End.Add(-time.Duration(r.Duration) * time.Millisecond), end: r.End,
			listener: r.Listener})
		return nil
	})
	if err != nil {
		return StreamData{}, err
	}
	groups := groupBroadcasts(sessions)
	// sessions are read by their end, and pruning removes those that ended before now-keep, so
	// a broadcast that started less than broadcastGap after the later of the two edges can have
	// lost sessions; it is left out instead of shown cut
	edge := from
	if keep > 0 && now.Add(-keep).After(edge) {
		edge = now.Add(-keep)
	}
	if len(groups) > 0 && groups[0][0].start.Before(edge.Add(broadcastGap)) {
		groups = groups[1:]
	}
	if len(groups) > streamBroadcasts {
		groups = groups[len(groups)-streamBroadcasts:]
	}
	data := StreamData{Untimed: untimed}
	for _, group := range slices.Backward(groups) {
		data.Broadcasts = append(data.Broadcasts, broadcastStat(group, loc))
	}
	if len(groups) > 0 {
		data.ChartJSON = buildStreamChart(groups[len(groups)-1], loc)
	}
	return data, nil
}

// groupBroadcasts sorts sessions by start and splits them where nobody was connected for
// broadcastGap or more, oldest broadcast first
func groupBroadcasts(sessions []session) [][]session {
	slices.SortFunc(sessions, func(a, b session) int { return a.start.Compare(b.start) })
	var groups [][]session
	var groupEnd time.Time
	for _, s := range sessions {
		if len(groups) == 0 || s.start.Sub(groupEnd) >= broadcastGap {
			groups = append(groups, nil)
			groupEnd = s.end
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], s)
		if s.end.After(groupEnd) {
			groupEnd = s.end
		}
	}
	return groups
}

// broadcastStat summarises one broadcast's sessions, sorted by start
func broadcastStat(group []session, loc *time.Location) BroadcastStat {
	start, end := group[0].start, group[0].end
	listeners := map[string]struct{}{}
	var total time.Duration
	for _, s := range group {
		if s.end.After(end) {
			end = s.end
		}
		listeners[s.listener] = struct{}{}
		total += s.end.Sub(s.start)
	}
	localStart, localEnd := start.In(loc), end.In(loc)
	startLbl, endLbl := localStart.Format("2006-01-02 15:04"), localEnd.Format("2006-01-02 15:04")
	_, startOffset := localStart.Zone()
	if _, endOffset := localEnd.Zone(); startOffset != endOffset {
		// across a clock change, which can repeat a wall time, the labels say which side they are on
		startLbl += " " + localStart.Format("MST")
		endLbl += " " + localEnd.Format("MST")
	}
	return BroadcastStat{
		Start:      start.UTC().Format(time.RFC3339),
		StartLbl:   startLbl,
		End:        end.UTC().Format(time.RFC3339),
		EndLbl:     endLbl,
		Peak:       peakListeners(group),
		Listeners:  len(listeners),
		AvgMinutes: int((total / time.Duration(len(group))).Round(time.Minute) / time.Minute),
	}
}

// peakListeners is the most distinct listeners connected at one instant. A listener with
// overlapping sessions, two tabs or a reconnect while nginx holds the stalled connection,
// counts once, and a session ending as another starts does not overlap it.
func peakListeners(group []session) int {
	type event struct {
		at       time.Time
		delta    int
		listener string
	}
	events := make([]event, 0, 2*len(group))
	for _, s := range group {
		events = append(events, event{at: s.start, delta: 1, listener: s.listener}, event{at: s.end, delta: -1, listener: s.listener})
	}
	slices.SortFunc(events, func(a, b event) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return a.delta - b.delta // ends before starts at the same instant
	})
	open := map[string]int{} // sessions open per listener
	peak, listeners := 0, 0
	for _, e := range events {
		before := open[e.listener]
		open[e.listener] += e.delta
		switch {
		case before == 0 && open[e.listener] > 0:
			listeners++
		case before > 0 && open[e.listener] == 0:
			listeners--
		}
		peak = max(peak, listeners)
	}
	return peak
}

// echartsStreamOption is the ECharts option for the listeners chart: a time axis and one
// stepped line
type echartsStreamOption struct {
	UseUTC  bool                  `json:"useUTC"` // the times are wall times of the dashboard's zone, see wallMillis
	XAxis   echartsAxis           `json:"xAxis"`
	YAxis   echartsAxis           `json:"yAxis"`
	Series  []echartsStreamSeries `json:"series"`
	Tooltip echartsTooltip        `json:"tooltip"`
	Grid    echartsGrid           `json:"grid"`
}

type echartsStreamSeries struct {
	Type       string    `json:"type"`
	Step       string    `json:"step"`
	ShowSymbol bool      `json:"showSymbol"`
	Data       [][]int64 `json:"data"` // [[minute start in ms, listeners connected during the minute], ...]
}

// buildStreamChart counts, for each minute from the broadcast's first connection to its last
// disconnection, the distinct listeners connected at some point in that minute
func buildStreamChart(group []session, loc *time.Location) template.JS {
	first := group[0].start.Truncate(time.Minute)
	last := group[0].end
	for _, s := range group {
		if s.end.After(last) {
			last = s.end
		}
	}
	minutes := int(last.Sub(first)/time.Minute) + 1
	// each listener's sessions as minute ranges, merged where they touch, so a reconnect within
	// a minute counts that listener once; a session covers the minute of its start through the
	// minute of the last instant before its end, so one ending on a minute boundary stops there
	type span struct{ from, to int }
	spans := map[string][]span{}
	for _, s := range group {
		from := int(s.start.Sub(first) / time.Minute)
		to := max(from, int((s.end.Sub(first)-time.Nanosecond)/time.Minute))
		spans[s.listener] = append(spans[s.listener], span{from: from, to: to})
	}
	diff := make([]int, minutes+1)
	for _, list := range spans {
		slices.SortFunc(list, func(a, b span) int { return a.from - b.from })
		cur := list[0]
		for _, sp := range list[1:] {
			if sp.from <= cur.to {
				cur.to = max(cur.to, sp.to)
				continue
			}
			diff[cur.from]++
			diff[cur.to+1]--
			cur = sp
		}
		diff[cur.from]++
		diff[cur.to+1]--
	}
	// the chart draws wall times, so the minutes of an hour a clock goes back share the
	// points of their wall times, with the most listeners of the two
	byX := map[int64]int64{}
	open := 0
	for m := range minutes {
		open += diff[m]
		x := wallMillis(first.Add(time.Duration(m)*time.Minute), loc)
		byX[x] = max(byX[x], int64(open))
	}
	data := make([][]int64, 0, len(byX))
	for x, n := range byX {
		data = append(data, []int64{x, n})
	}
	slices.SortFunc(data, func(a, b []int64) int { return cmp.Compare(a[0], b[0]) })
	opt := echartsStreamOption{
		UseUTC:  true,
		XAxis:   echartsAxis{Type: axisTime},
		YAxis:   echartsAxis{Type: axisValue, Name: "Listeners"},
		Series:  []echartsStreamSeries{{Type: seriesLine, Step: "end", Data: data, ShowSymbol: len(data) == 1}},
		Tooltip: axisTooltip,
		Grid:    chartGrid,
	}
	b, err := json.Marshal(opt)
	if err != nil {
		return template.JS("{}")
	}
	return template.JS(b) //nolint:gosec // trusted server-generated JSON
}
