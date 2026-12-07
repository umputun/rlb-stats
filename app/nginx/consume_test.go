package nginx

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
	"github.com/umputun/rlb-stats/app/useragent"
)

// recordingEngine records what the consumer saves. A batch holding a candle for failMinute
// fails as a whole, the way a bolt transaction does.
type recordingEngine struct {
	mu         sync.Mutex
	saved      []store.Candle
	batches    []int                // candles in each SaveBatch call, failed ones included
	positions  []store.TailPosition // position of each successful SaveBatch call with a log path
	records    []store.Record       // records of every SaveBatch call
	failMinute time.Time
}

func (r *recordingEngine) SaveBatch(b store.Batch) error {
	cs, logPath, pos := b.Candles, b.LogPath, b.Pos
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, b.Records...)
	r.batches = append(r.batches, len(cs))
	for _, c := range cs {
		if !r.failMinute.IsZero() && c.StartMinute.Equal(r.failMinute) {
			return errors.New("boom")
		}
	}
	r.saved = append(r.saved, cs...)
	if logPath != "" {
		r.positions = append(r.positions, pos)
	}
	return nil
}

// consume runs a Consumer that counts a request of a byte or more as a download, with client
// IPs as listener ids, so each test line counts unless a test repeats a listener and file
func consume(in <-chan Line, filter Filter, agg Aggregator, engine Saver, logPath string) {
	(&Consumer{Filter: filter, Agg: agg, Engine: engine, LogPath: logPath, Counter: &Counter{MinBytes: 1}}).Run(in)
}

// consumeCF runs consume for nginx behind Cloudflare, trusting its client IP and country headers
func consumeCF(in <-chan Line, filter Filter, agg Aggregator, engine Saver) {
	(&Consumer{Filter: filter, Agg: agg, Engine: engine, Counter: &Counter{MinBytes: 1}, Cloudflare: true}).Run(in)
}

// lineChan returns a closed channel holding texts as lines of one file (inode 7), with the
// end offsets they would have in it
func lineChan(texts ...string) chan Line {
	ch := make(chan Line, len(texts))
	var end int64
	for _, s := range texts {
		end += int64(len(s)) + 1
		ch <- Line{Text: s, Inode: 7, End: end}
	}
	close(ch)
	return ch
}

// minuteLine is a valid log line for /a.mp3 from ip, m minutes after 21:00:30 UTC on 26 April 2026
func minuteLine(m int, ip string) string {
	ts := time.Date(2026, time.April, 26, 21, 0, 30, 0, time.UTC).Add(time.Duration(m) * time.Minute)
	return fmt.Sprintf(`%s - - [%s] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`, ip, ts.Format(timeLayout))
}

func TestConsumeFiltersAndSaves(t *testing.T) {
	// three valid lines in two minutes. the aggregator emits the 21:52 candle at the minute
	// boundary, and Consume flushes the 21:53 one when its input closes
	in := lineChan(
		`10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`,
		`10.0.0.2 - - [26/Apr/2026:21:52:45 +0000] "GET /a.mp3 HTTP/2.0" 200 200 "cdn" "-" "x" https "-" "-" "-"`,
		`10.0.0.3 - - [26/Apr/2026:21:53:01 +0000] "GET /b.mp3 HTTP/2.0" 200 300 "cdn" "-" "x" https "-" "-" "-"`,
	)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)

	consume(in, filter, &store.Aggregator{}, engine, "")

	require.Len(t, engine.saved, 2)
	c := engine.saved[0]
	assert.True(t, c.StartMinute.Equal(time.Date(2026, time.April, 26, 21, 52, 0, 0, time.UTC)), "candle minute is 21:52 UTC")
	assert.Equal(t, 2, c.Nodes["all"].Volume, "two 21:52 downloads")
	assert.Equal(t, int64(300), c.Nodes["all"].Bytes, "100+200 bytes")
	assert.Equal(t, 1, engine.saved[1].Nodes["all"].Volume, "the 21:53 download, flushed at the end")
	assert.Empty(t, engine.positions, "no log path, no position records")
}

func TestConsumeDropsBadLines(t *testing.T) {
	// a mix of good and bad lines: bad ones are logged + skipped, good ones are counted
	in := lineChan(
		"not an nginx line",
		`10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`,
		`10.0.0.2 - - [26/Apr/2026:21:53:30 +0000] "GET /a.mp3 HTTP/2.0" 200 50 "cdn" "-" "x" https "-" "-" "-"`,
	)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	consume(in, filter, &store.Aggregator{}, engine, "")

	require.Len(t, engine.saved, 2, "the bad line is skipped, the two good ones land in their minutes")
	assert.Equal(t, 1, engine.saved[0].Nodes["all"].Volume)
	assert.Equal(t, 1, engine.saved[1].Nodes["all"].Volume)
}

func TestConsumeAppliesFilter(t *testing.T) {
	// GET only, status 200,206, *.mp3. A 304 html hit and an api json hit must be dropped
	in := lineChan(
		`10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /p/foo HTTP/2.0" 304 0 "radio-t.com" "-" "x" https "-" "-" "-"`,
		`10.0.0.2 - - [26/Apr/2026:21:52:31 +0000] "GET /site-api/last/1 HTTP/2.0" 200 100 "radio-t.com" "-" "x" https "-" "-" "-"`,
		`10.0.0.3 - - [26/Apr/2026:21:52:32 +0000] "GET /rt.mp3 HTTP/2.0" 206 999 "cdn" "-" "x" https "-" "-" "-"`,
		`10.0.0.4 - - [26/Apr/2026:21:53:00 +0000] "GET /other.mp3 HTTP/2.0" 200 123 "cdn" "-" "x" https "-" "-" "-"`,
	)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, []int{200, 206}, []string{"*.mp3"}, nil)
	require.NoError(t, err)
	consume(in, filter, &store.Aggregator{}, engine, "")

	require.Len(t, engine.saved, 2)
	c := engine.saved[0]
	assert.Equal(t, 1, c.Nodes["all"].Volume, "only the mp3 206 line passed the filter")
	assert.Equal(t, int64(999), c.Nodes["all"].Bytes)
}

func TestConsumeContinuesOnSaveError(t *testing.T) {
	// unbuffered, so each minute is saved on its own: saving 21:52 fails and records no
	// position, 21:53 and the flushed 21:54 still land with theirs
	in := make(chan Line)
	engine := &recordingEngine{failMinute: time.Date(2026, time.April, 26, 21, 52, 0, 0, time.UTC)}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		consume(in, filter, &store.Aggregator{}, engine, "/var/log/access.log")
		close(done)
	}()
	for i, m := range []int{52, 53, 54} {
		in <- Line{Text: minuteLine(m, "10.0.0.1"), Inode: 7, End: int64(i + 1)}
	}
	close(in)
	<-done

	require.Len(t, engine.saved, 2, "one save failed, the others succeeded; consumer kept running")
	assert.Equal(t, []int{1, 1, 1}, engine.batches, "the failed minute is not saved again")
	assert.True(t, engine.saved[0].StartMinute.Equal(time.Date(2026, time.April, 26, 21, 53, 0, 0, time.UTC)))
	assert.True(t, engine.saved[1].StartMinute.Equal(time.Date(2026, time.April, 26, 21, 54, 0, 0, time.UTC)))
	assert.Equal(t, []store.TailPosition{{Inode: 7, Offset: 2}, {Inode: 7, Offset: 3}}, engine.positions)
}

func TestConsumeBatchesBacklog(t *testing.T) {
	tests := []struct {
		name        string
		minutes     int
		wantBatches []int
	}{
		{name: "backlog of a few minutes is one batch, then the final flush", minutes: 5, wantBatches: []int{4, 1}},
		{name: "backlog over maxBatch is split", minutes: maxBatch + 501, wantBatches: []int{maxBatch, 500, 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// every line is queued before Consume starts, as when the tailer reads an existing log
			texts := make([]string, tc.minutes)
			for m := range tc.minutes {
				texts[m] = minuteLine(m, fmt.Sprintf("10.0.%d.%d", m/256, m%256)) // a listener per minute
			}
			engine := &recordingEngine{}
			filter, err := NewFilter(nil, nil, nil, nil)
			require.NoError(t, err)
			consume(lineChan(texts...), filter, &store.Aggregator{}, engine, "")

			assert.Equal(t, tc.wantBatches, engine.batches)
			require.Equal(t, tc.minutes, len(engine.saved))
			for i, c := range engine.saved {
				assert.Equal(t, 1, c.Nodes["all"].Volume, "minute %d", i)
			}
		})
	}
}

func TestConsumeSavesEachCandleWhenCaughtUp(t *testing.T) {
	// an unbuffered channel never has a line waiting, as when tailing a live log: each candle is
	// saved as soon as the aggregator emits it, without waiting for more
	in := make(chan Line)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		consume(in, filter, &store.Aggregator{}, engine, "")
		close(done)
	}()
	for m := range 4 {
		in <- Line{Text: minuteLine(m, "10.0.0.1"), Inode: 7, End: int64(m + 1)}
	}
	close(in)
	<-done
	assert.Equal(t, []int{1, 1, 1, 1}, engine.batches, "three minute boundaries, then the final flush")
	assert.Len(t, engine.saved, 4)
}

func TestConsumeSavesBacklogBeforeMoreLinesArrive(t *testing.T) {
	// the backlog ends on a line that emits no candle (a second line in the last minute), and
	// the log then goes quiet with the channel still open: the held candles must be saved
	// without waiting for the next minute's line
	in := make(chan Line, 8)
	for i, s := range []string{minuteLine(0, "10.0.0.1"), minuteLine(1, "10.0.0.1"), minuteLine(2, "10.0.0.1"),
		minuteLine(3, "10.0.0.1"), minuteLine(4, "10.0.0.1"), minuteLine(4, "10.0.0.2")} {
		in <- Line{Text: s, Inode: 7, End: int64(i + 1)}
	}
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		consume(in, filter, &store.Aggregator{}, engine, "")
		close(done)
	}()

	require.Eventually(t, func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.saved) == 4
	}, time.Second, 10*time.Millisecond, "minutes 0-3 saved while the channel is open and empty")
	close(in)
	<-done
}

func TestConsumeRecordsPosition(t *testing.T) {
	// lines a, b in minute 0, c in minute 1, d (filtered) and e in minute 2
	texts := []string{minuteLine(0, "10.0.0.1"), minuteLine(0, "10.0.0.2"), minuteLine(1, "10.0.0.1"),
		`10.0.0.9 - - [26/Apr/2026:21:02:10 +0000] "GET /x.html HTTP/2.0" 200 1 "cdn" "-" "x" https "-" "-" "-"`,
		minuteLine(2, "10.0.0.1")}
	ends := make([]int64, len(texts))
	var end int64
	for i, s := range texts {
		end += int64(len(s)) + 1
		ends[i] = end
	}

	t.Run("each save records where the first uncounted line starts", func(t *testing.T) {
		// unbuffered, so every candle is saved as it is emitted
		in := make(chan Line)
		engine := &recordingEngine{}
		filter, err := NewFilter(nil, nil, []string{"*.mp3"}, nil)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			consume(in, filter, &store.Aggregator{}, engine, "/var/log/access.log")
			close(done)
		}()
		for i, s := range texts {
			in <- Line{Text: s, Inode: 7, End: ends[i]}
		}
		close(in)
		<-done
		assert.Equal(t, []store.TailPosition{
			{Inode: 7, Offset: ends[1]}, // minute 0 saved when c arrived: c is not counted yet
			{Inode: 7, Offset: ends[3]}, // minute 1 saved when e arrived: d was filtered, e starts at its end
			{Inode: 7, Offset: ends[4]}, // minute 2 flushed at the end: everything read is counted
		}, engine.positions)
	})

	t.Run("filtered lines alone still move the position at the end", func(t *testing.T) {
		engine := &recordingEngine{}
		filter, err := NewFilter(nil, nil, []string{"*.mp3"}, nil)
		require.NoError(t, err)
		consume(lineChan(texts[3]), filter, &store.Aggregator{}, engine, "/var/log/access.log")
		assert.Empty(t, engine.saved)
		assert.Equal(t, []store.TailPosition{{Inode: 7, Offset: int64(len(texts[3]) + 1)}},
			engine.positions)
	})
}

func TestConsumeNoPositionBeforeTheFirstLine(t *testing.T) {
	// a candle emitted by the very first line holds nothing from this log, so it records no position
	agg := &store.Aggregator{}
	_, _ = agg.Store(store.LogRecord{FromIP: "9.9.9.9", FileName: "/x.mp3", DestHost: "rlb", Date: time.Date(2026, 4, 26, 20, 0, 0, 0, time.UTC)})
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	in := make(chan Line)
	done := make(chan struct{})
	go func() {
		consume(in, filter, agg, engine, "/var/log/access.log")
		close(done)
	}()
	in <- Line{Text: minuteLine(0, "10.0.0.1"), Inode: 7, Head: "h", End: 10}
	require.Eventually(t, func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.saved) == 1
	}, time.Second, 10*time.Millisecond)
	engine.mu.Lock()
	assert.Empty(t, engine.positions, "the 20:00 candle came from elsewhere")
	engine.mu.Unlock()
	close(in)
	<-done
	assert.Equal(t, []store.TailPosition{{Inode: 7, Offset: 10, Head: "h"}}, engine.positions, "the flush at the end records the line")
}

func TestConsumeRecords(t *testing.T) {
	// two requests in minute 0, one in minute 1; records go out with the candle of their minute
	ua := "Overcast/3.0 (+http://overcast.fm/; iOS podcast app)"
	line := func(sec int, ip, rng string, bytes int) string {
		ts := time.Date(2026, time.April, 26, 21, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second)
		return fmt.Sprintf(`%s - - [%s] "GET /e.mp3 HTTP/2.0" 206 %d "cdn" "-" "%s" https "-" "DE" "%s" 1.250`,
			ip, ts.Format(timeLayout), bytes, ua, rng)
	}
	in := make(chan Line)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	c := &Consumer{Filter: filter, Agg: &store.Aggregator{}, Engine: engine, LogPath: "/var/log/access.log",
		Cloudflare: true, Counter: &Counter{MinBytes: 1000},
		Listener: func(ip, userAgent string) string { return "id:" + ip + ":" + userAgent[:8] },
		Classify: func(string) useragent.Agent {
			return useragent.Agent{Name: "Overcast", Kind: useragent.App, Category: "mobile"}
		},
	}
	done := make(chan struct{})
	go func() { c.Run(in); close(done) }()
	in <- Line{Text: line(5, "10.0.0.1", "bytes=0-1", 2), Inode: 7, End: 1}
	in <- Line{Text: line(20, "10.0.0.1", "bytes=0-", 4000), Inode: 7, End: 2}
	in <- Line{Text: line(70, "10.0.0.1", "bytes=4000-", 4000), Inode: 7, End: 3}
	require.Eventually(t, func() bool {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		return len(engine.records) == 2
	}, time.Second, 10*time.Millisecond, "minute 0's records saved with its candle, minute 1's still held")
	close(in)
	<-done

	require.Len(t, engine.records, 3)
	r := engine.records[1]
	assert.True(t, r.End.Equal(time.Date(2026, time.April, 26, 21, 0, 20, 0, time.UTC)), "end %s", r.End)
	r.End = time.Time{}
	assert.Equal(t, store.Record{Duration: 1250, Timed: true,
		File: "/e.mp3", Host: "cdn", Status: 206, Bytes: 4000, Range: "bytes=0-", Listener: "id:10.0.0.1:Overcast",
		App: "Overcast", Kind: "app", Device: "mobile", Country: "DE", Counted: true}, r)
	assert.False(t, engine.records[0].Counted, "a probe is recorded, never counted")
	assert.False(t, engine.records[2].Counted, "the listener's window already counted")
	require.Len(t, engine.saved, 2)
	assert.Equal(t, 1, engine.saved[0].Nodes["all"].Volume)
	assert.Equal(t, int64(4002), engine.saved[0].Nodes["all"].Bytes, "every request's bytes, the probe's too")
	assert.Equal(t, 0, engine.saved[1].Nodes["all"].Volume)
	assert.Equal(t, int64(4000), engine.saved[1].Nodes["all"].Bytes)
	assert.Equal(t, []store.TailPosition{{Inode: 7, Offset: 2}, {Inode: 7, Offset: 3}}, engine.positions)
}

func TestConsumeApps(t *testing.T) {
	line := func(sec int, ua string) string {
		ts := time.Date(2026, time.April, 26, 21, 0, sec, 0, time.UTC)
		return fmt.Sprintf(`10.0.0.%d - - [%s] "GET /e.mp3 HTTP/2.0" 200 4000 "cdn" "-" "%s" https "-" "-" "-" 1.250`,
			sec, ts.Format(timeLayout), ua)
	}
	classify := func(ua string) useragent.Agent {
		if strings.HasPrefix(ua, "Overcast") {
			return useragent.Agent{Name: "Overcast", Kind: useragent.App}
		}
		return useragent.Agent{}
	}
	// the last line repeats the first listener's request for the file, which is not a new download
	lines := []string{line(1, "Overcast/3.0"), line(2, "Overcast/3.0"), line(3, "curl-ish/1.0"),
		strings.Replace(line(1, "Overcast/3.0"), ":01 +0000", ":40 +0000", 1)}
	run := func(classify func(string) useragent.Agent) map[string]int {
		filter, err := NewFilter(nil, nil, nil, nil)
		require.NoError(t, err)
		engine := &recordingEngine{}
		c := &Consumer{Filter: filter, Agg: &store.Aggregator{}, Engine: engine, Counter: &Counter{MinBytes: 1}, Classify: classify}
		c.Run(lineChan(lines...))
		require.Len(t, engine.saved, 1)
		assert.Equal(t, 3, engine.saved[0].Nodes[store.AllNode].Volume)
		return engine.saved[0].Nodes[store.AllNode].Apps
	}
	assert.Equal(t, map[string]int{"Overcast": 2, store.UnknownApp: 1}, run(classify),
		"each download counts under its app, an unrecognised agent under UnknownApp")
	assert.Empty(t, run(nil), "without a classifier no app is counted")
}

func TestConsumeLocates(t *testing.T) {
	// a stub database: one address it knows, another it does not
	locate := func(ip string) geo.Location {
		if ip == "192.0.2.17" {
			return geo.Location{Country: "GB", City: "London", LatLon: &[2]float64{51.51, -0.09}}
		}
		return geo.Location{}
	}
	line := func(sec int, remote, cfIP, cfCountry string) string {
		ts := time.Date(2026, time.April, 26, 21, 0, sec, 0, time.UTC)
		return fmt.Sprintf(`%s - - [%s] "GET /e.mp3 HTTP/2.0" 200 4000 "cdn" "-" "Overcast/3.0" https "%s" "%s" "-" 1.250`,
			remote, ts.Format(timeLayout), cfIP, cfCountry)
	}
	tests := []struct {
		name        string
		line        string
		cloudflare  bool
		locate      func(string) geo.Location
		wantCountry string
		wantCity    string
		wantLatLon  *[2]float64
	}{
		{name: "the database locates $remote_addr", line: line(1, "192.0.2.17", "-", "-"), locate: locate,
			wantCountry: "GB", wantCity: "London", wantLatLon: &[2]float64{51.51, -0.09}},
		{name: "an address the database lacks has no location", line: line(2, "203.0.113.9", "-", "-"), locate: locate},
		{name: "without a database there is no location", line: line(3, "192.0.2.17", "-", "-")},
		{name: "a forged country header is ignored without --nginx-cloudflare", line: line(4, "203.0.113.9", "192.0.2.17", "FR"),
			locate: locate},
		{name: "behind Cloudflare the database locates the client from CF-Connecting-IP, over CF-IPCountry",
			line: line(5, "203.0.113.9", "192.0.2.17", "FR"), cloudflare: true, locate: locate, wantCountry: "GB", wantCity: "London",
			wantLatLon: &[2]float64{51.51, -0.09}},
		{name: "behind Cloudflare without CF-Connecting-IP the edge is not looked up",
			line: line(7, "192.0.2.17", "-", "FR"), cloudflare: true, locate: locate, wantCountry: "FR"},
		{name: "behind Cloudflare its country fills in where the database has none",
			line: line(6, "192.0.2.17", "203.0.113.9", "FR"), cloudflare: true, locate: locate, wantCountry: "FR"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			filter, err := NewFilter(nil, nil, nil, nil)
			require.NoError(t, err)
			engine := &recordingEngine{}
			c := &Consumer{Filter: filter, Agg: &store.Aggregator{}, Engine: engine, Counter: &Counter{MinBytes: 1},
				Cloudflare: tc.cloudflare, Locate: tc.locate}
			c.Run(lineChan(tc.line))

			require.Len(t, engine.records, 1)
			assert.Equal(t, tc.wantCountry, engine.records[0].Country)
			assert.Equal(t, tc.wantCity, engine.records[0].City)
			assert.Equal(t, tc.wantLatLon, engine.records[0].LatLon)
			require.Len(t, engine.saved, 1)
			countries := engine.saved[0].Nodes[store.AllNode].Countries
			if tc.wantCountry == "" {
				assert.Empty(t, countries)
				return
			}
			assert.Equal(t, map[string]int{tc.wantCountry: 1}, countries, "the minute counts the download under its country")
		})
	}
}

func TestConsumeStream(t *testing.T) {
	at := func(min, sec int) string {
		return time.Date(2026, time.December, 5, 20, min, sec, 0, time.UTC).Format(timeLayout)
	}
	stream := func(min, sec int, ip string, seconds float64) string {
		return fmt.Sprintf(`%s - - [%s] "GET / HTTP/1.1" 200 %d "stream.radio-t.com" "-" "AntennaPod/3.5.0" https "-" "-" "-" %.3f`,
			ip, at(min, sec), int(seconds)*16000, seconds)
	}
	download := func(min, sec int, ip string) string {
		return fmt.Sprintf(`%s - - [%s] "GET /rt_podcast1010.mp3 HTTP/2.0" 200 2097152 "cdn.radio-t.com" "-" "Overcast/3.0" https "-" "-" "-" 0.500`,
			ip, at(min, sec))
	}
	// the download filters keep cdn mp3s only, as the compose example sets them
	filter, err := NewFilter(nil, []int{200, 206}, []string{"*.mp3"}, []string{"cdn.radio-t.com"})
	require.NoError(t, err)
	newConsumer := func(engine Saver) *Consumer {
		return &Consumer{Filter: filter, Agg: &store.Aggregator{}, Engine: engine, LogPath: "/var/log/access.log",
			Counter: &Counter{MinBytes: 1}, Stream: Stream{Host: "stream.radio-t.com", Path: "/"}}
	}

	t.Run("a session is a record, not a download", func(t *testing.T) {
		engine := &recordingEngine{}
		newConsumer(engine).Run(lineChan(download(0, 10, "10.0.0.8"), stream(0, 20, "10.0.0.1", 3600), download(1, 5, "10.0.0.9")))

		require.Len(t, engine.records, 3)
		s := engine.records[1]
		assert.True(t, s.Stream)
		assert.False(t, s.Counted, "a session is never a download")
		assert.Equal(t, "/", s.File)
		assert.Equal(t, int64(3600_000), s.Duration)
		assert.True(t, s.Timed)
		for _, c := range engine.saved {
			all := c.Nodes[store.AllNode]
			assert.NotContains(t, all.Files, "/", "the stream is not a file")
			_, ok := c.Nodes["stream.radio-t.com"]
			assert.False(t, ok, "the stream host is not a node of the minute counts")
		}
		assert.Equal(t, 2, engine.saved[0].Nodes[store.AllNode].Volume+engine.saved[1].Nodes[store.AllNode].Volume,
			"both downloads count, the session does not")
	})

	t.Run("sessions after the last download are saved when the input closes", func(t *testing.T) {
		engine := &recordingEngine{}
		lines := []string{stream(0, 20, "10.0.0.1", 600), stream(3, 0, "10.0.0.2", 1200)}
		newConsumer(engine).Run(lineChan(lines...))
		require.Len(t, engine.records, 2, "minutes with sessions only make no candle, and their records still go out")
		assert.Empty(t, engine.saved)
		require.NotEmpty(t, engine.positions)
		assert.Equal(t, int64(len(lines[0])+1+len(lines[1])+1), engine.positions[len(engine.positions)-1].Offset,
			"the position covers both lines")
	})

	t.Run("sessions are saved as soon as the input is drained, without waiting for a download", func(t *testing.T) {
		engine := &recordingEngine{}
		in := make(chan Line)
		done := make(chan struct{})
		go func() {
			newConsumer(engine).Run(in)
			close(done)
		}()
		in <- Line{Text: download(0, 10, "10.0.0.8"), Inode: 7, End: 100}
		in <- Line{Text: stream(0, 20, "10.0.0.1", 600), Inode: 7, End: 200}
		require.Eventually(t, func() bool {
			engine.mu.Lock()
			defer engine.mu.Unlock()
			return len(engine.records) == 2
		}, time.Second, 5*time.Millisecond, "both records stored while the log stays open")
		engine.mu.Lock()
		assert.Equal(t, int64(200), engine.positions[len(engine.positions)-1].Offset, "past the session's line")
		engine.mu.Unlock()

		in <- Line{Text: download(0, 40, "10.0.0.9"), Inode: 7, End: 300} // the rest of the same minute
		close(in)
		<-done
		volume := 0
		for _, c := range engine.saved {
			volume += c.Nodes[store.AllNode].Volume
		}
		assert.Equal(t, 2, volume, "the minute saved in two parts still counts both downloads")
	})

	t.Run("a failed save is not followed by a position past it at shutdown", func(t *testing.T) {
		engine := &recordingEngine{failMinute: time.Date(2026, time.December, 5, 20, 0, 0, 0, time.UTC)}
		in := make(chan Line)
		done := make(chan struct{})
		go func() {
			newConsumer(engine).Run(in)
			close(done)
		}()
		in <- Line{Text: download(0, 10, "10.0.0.8"), Inode: 7, End: 100}
		in <- Line{Text: stream(0, 20, "10.0.0.1", 600), Inode: 7, End: 200} // drained: the flush fails
		require.Eventually(t, func() bool {
			engine.mu.Lock()
			defer engine.mu.Unlock()
			return len(engine.batches) == 1
		}, time.Second, 5*time.Millisecond)
		close(in)
		<-done
		assert.Empty(t, engine.positions, "the next run reads both lines again")
	})

	t.Run("a backlog of sessions alone is saved in batches", func(t *testing.T) {
		engine := &recordingEngine{}
		lines := make([]string, 0, maxBatch+5)
		for i := range maxBatch + 5 {
			lines = append(lines, stream(i/60, i%60, fmt.Sprintf("10.1.%d.%d", i/250, i%250), 60))
		}
		newConsumer(engine).Run(lineChan(lines...))
		require.Len(t, engine.records, maxBatch+5)
		assert.Greater(t, len(engine.batches), 1, "the sessions did not wait for the end in one transaction")
	})

	t.Run("method and status still apply to the stream", func(t *testing.T) {
		engine := &recordingEngine{}
		head := strings.Replace(stream(0, 20, "10.0.0.1", 60), `"GET /`, `"HEAD /`, 1)
		refused := strings.Replace(stream(0, 30, "10.0.0.2", 60), `HTTP/1.1" 200`, `HTTP/1.1" 403`, 1)
		newConsumer(engine).Run(lineChan(head, refused))
		assert.Empty(t, engine.records)
	})

	t.Run("without a stream host the request is filtered like any other", func(t *testing.T) {
		engine := &recordingEngine{}
		c := newConsumer(engine)
		c.Stream = Stream{}
		c.Run(lineChan(stream(0, 20, "10.0.0.1", 600)))
		assert.Empty(t, engine.records)
	})
}
