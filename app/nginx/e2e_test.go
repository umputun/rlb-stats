package nginx

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// collectingEngine captures every Save and lets the test inspect what landed.
type collectingEngine struct {
	mu    sync.Mutex
	saved []store.Candle
}

func (e *collectingEngine) Save(c store.Candle) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saved = append(e.saved, c)
	return nil
}

func (e *collectingEngine) SaveBatch(b store.Batch) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saved = append(e.saved, b.Candles...)
	return nil
}

// TestEndToEndUmputunSample is the regression anchor for the whole PR: umputun's seven
// real log lines (with the three CF fields appended as the plan requires) go through
// the exact pipeline main.go wires -- tailer stand-in → parser → filter → aggregator →
// engine.Save -- and the resulting candle must match the known-good counts, bandwidth
// and country breakdown. Flipping any assumption in the parser, filter, or dedup path
// surfaces here as a mismatched assertion.
//
// Dedup trap: the two mp3 lines share remote_addr 108.162.220.92 (a Cloudflare edge IP)
// but carry different cf_connecting_ip values. If the parser fell back to remote_addr,
// the Aggregator would collapse them to one download with half the bandwidth and this
// test would fail — proving the CF client-IP path is live.
func TestEndToEndUmputunSample(t *testing.T) {
	// read umputun's sample log lines verbatim; this is the authoritative input shape
	logFile, err := os.Open(filepath.Join("testdata", "sample.log"))
	require.NoError(t, err)
	defer logFile.Close()

	var texts []string
	scanner := bufio.NewScanner(logFile)
	for scanner.Scan() {
		texts = append(texts, scanner.Text())
	}
	require.NoError(t, scanner.Err())
	lines := lineChan(texts...)

	filter, err := NewFilter(
		nil,               // Methods: default (GET only)
		[]int{200, 206},   // Status: podcast-focused
		[]string{"*.mp3"}, // Paths: podcast-focused
		nil,               // Hosts: all
	)
	require.NoError(t, err)

	agg := &store.Aggregator{}
	engine := &collectingEngine{}
	consumeCF(lines, filter, agg, engine)

	// all seven lines are in minute 21:52; the aggregator only emits a candle on minute
	// change, so the candle comes out when Consume flushes the aggregator after its input
	// closes, as it does on SIGTERM. If that flush were missing the candle would be lost;
	// this is the integration check for that path too.
	_, held := agg.Flush()
	assert.False(t, held, "Consume flushed the aggregator when its input closed")

	require.Len(t, engine.saved, 1)
	c := engine.saved[0]

	// top-level: only the two mp3 lines passed the filter. 304 html hits, API json
	// hits and the news.radio-t.com post are all dropped.
	allNode, ok := c.Nodes[store.AllNode]
	require.True(t, ok, "candle must have the AllNode synthetic node")
	assert.Equal(t, 2, allNode.Volume, "exactly two downloads passed the default filter")
	assert.Equal(t, int64(2097152+139264), allNode.Bytes, "total bytes = both mp3 responses summed")

	// per-vhost: only cdn.radio-t.com saw downloads under the default filter
	cdn, ok := c.Nodes["cdn.radio-t.com"]
	require.True(t, ok, "cdn.radio-t.com must appear as a node (vhost from $http_host)")
	assert.Equal(t, 2, cdn.Volume)
	assert.Equal(t, int64(2097152+139264), cdn.Bytes)

	_, hasRadioT := c.Nodes["radio-t.com"]
	assert.False(t, hasRadioT, "radio-t.com host had only 304 and non-mp3 traffic, all filtered")
	_, hasNews := c.Nodes["news.radio-t.com"]
	assert.False(t, hasNews, "news.radio-t.com had non-mp3 traffic, all filtered")

	// files: only the one podcast ends up in AllNode's Files (counted twice: one 206, one 200)
	assert.Equal(t, 2, allNode.Files["/rt_podcast1010.mp3"])
	assert.Len(t, allNode.Files, 1, "no other paths survived the filter")

	// countries: both mp3 lines seeded CF-IPCountry; the US on the html/news traffic was
	// filtered out before reaching the aggregator. Dash and empty country codes elsewhere
	// collapsed to no country.
	assert.Equal(t, map[string]int{"DE": 1, "PL": 1}, allNode.Countries)

	// start minute matches the shared timestamp of all seven lines
	assert.True(t, c.StartMinute.Equal(time.Date(2026, time.April, 26, 21, 52, 0, 0, time.UTC)))
}

// TestEndToEndRegressionDedupUsesCFIP is the dedup-trap check: both mp3 lines share
// remote_addr 108.162.220.92, but different cf_connecting_ip values. Volume=2 proves
// dedup fires on the client IP, not the edge IP.
//
// Mutation test (verified by hand once): temporarily replace resolveClientIP's return
// with just `remote` and run — Volume collapses to 1, Bytes becomes 2097152+139264 but
// counted as one download, and this assertion fails. That is how to prove the test can
// detect the regression it claims to.
func TestEndToEndRegressionDedupUsesCFIP(t *testing.T) {
	// just the two mp3 lines, nothing else
	lines := lineChan(
		`108.162.220.92 - - [26/Apr/2026:21:52:32 +0000] "GET /rt_podcast1010.mp3 HTTP/2.0" 206 2097152 "cdn.radio-t.com" "-" "Podcasts/4025.510.6 CFNetwork/3860.500.112 Darwin/25.4.0" https "31.46.245.136" "DE" "bytes=0-2097151"`,
		`108.162.220.92 - - [26/Apr/2026:21:52:32 +0000] "GET /rt_podcast1010.mp3 HTTP/2.0" 200 139264 "cdn.radio-t.com" "-" "atc/1.0 watchOS/26.3" https "109.196.194.69" "PL" "-"`,
	)

	filter, err := NewFilter(nil, []int{200, 206}, []string{"*.mp3"}, nil)
	require.NoError(t, err)
	agg := &store.Aggregator{}
	engine := &collectingEngine{}
	consumeCF(lines, filter, agg, engine)

	require.Len(t, engine.saved, 1, "the minute is saved when Consume flushes the aggregator")
	c := engine.saved[0]
	assert.Equal(t, 2, c.Nodes[store.AllNode].Volume,
		"two distinct CF client IPs behind the same CF edge → two downloads; "+
			"if this collapsed to 1 the parser is using remote_addr instead of cf_connecting_ip")
}

// TestEndToEndIgnoresCloudflareHeadersByDefault sends one client's two requests with forged
// CF-Connecting-IP and CF-IPCountry straight to nginx: without Consumer.Cloudflare they
// are one listener's download from $remote_addr, with no country.
func TestEndToEndIgnoresCloudflareHeadersByDefault(t *testing.T) {
	line := `203.0.113.7 - - [26/Apr/2026:21:52:%02d +0000] "GET /rt_podcast1010.mp3 HTTP/2.0" 200 2097152 "cdn.radio-t.com" "-" "Overcast/3.0" https "%s" "%s" "-"`
	lines := lineChan(fmt.Sprintf(line, 1, "198.51.100.1", "DE"), fmt.Sprintf(line, 2, "198.51.100.2", "PL"))

	filter, err := NewFilter(nil, []int{200, 206}, []string{"*.mp3"}, nil)
	require.NoError(t, err)
	engine := &collectingEngine{}
	consume(lines, filter, &store.Aggregator{}, engine, "")

	require.Len(t, engine.saved, 1)
	all := engine.saved[0].Nodes[store.AllNode]
	assert.Equal(t, 1, all.Volume, "forged client IPs must not split one listener into two")
	assert.Empty(t, all.Countries, "a forged country must not be recorded")
}

// TestEndToEndRestartResumes runs tailer, consumer and bolt store, stops them, appends to
// the log while they are down and starts them again from the saved position with the counting
// windows restored, as main.go does. The same two listeners download the file every minute,
// so the 24-hour rule counts each once in all, and every minute's bytes are counted once:
// without the saved position the second run would skip the lines written while it was down
// or read the first run's lines again, and without the restored windows it would count both
// listeners a second time.
func TestEndToEndRestartResumes(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "access.log")
	dbPath := filepath.Join(dir, "stats.bd")
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)

	appendMinutes := func(from, to int) {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		require.NoError(t, err)
		for m := from; m < to; m++ {
			_, err = fmt.Fprintf(f, "%s\n%s\n", minuteLine(m, "10.0.0.1"), minuteLine(m, "10.0.0.2"))
			require.NoError(t, err)
		}
		require.NoError(t, f.Close())
	}
	// run starts the pipeline, waits until the candle for minute wantMinute is stored, which
	// happens once the line after it is read, then stops it the way SIGTERM does
	run := func(wantMinute int) {
		engine, err := store.NewBolt(dbPath)
		require.NoError(t, err)
		tl := Tailer{Path: logPath, FromStart: true, PollInterval: 10 * time.Millisecond}
		if pos, ok, perr := engine.TailPosition(logPath); perr == nil && ok {
			tl.Start = &pos
		}
		counter := &Counter{MinBytes: 150} // each listener's two minutes add up to a download
		_, err = RestoreCounter(context.Background(), engine, counter)
		require.NoError(t, err)
		c := &Consumer{Filter: filter, Agg: &store.Aggregator{}, Engine: engine, LogPath: logPath, Counter: counter}
		ctx, cancel := context.WithCancel(context.Background())
		lines := make(chan Line, 16)
		var wg sync.WaitGroup
		wg.Go(func() { tl.Run(ctx, lines) })
		wg.Go(func() { c.Run(lines) })
		want := time.Date(2026, time.April, 26, 21, wantMinute, 0, 0, time.UTC)
		require.Eventually(t, func() bool {
			_, newest, terr := engine.TimeRange(context.Background())
			return terr == nil && !newest.Before(want)
		}, 2*time.Second, 10*time.Millisecond)
		cancel()
		wg.Wait()
		require.NoError(t, engine.Close())
	}

	appendMinutes(0, 3)
	run(1)              // minutes 0 and 1 stored as read, minute 2 flushed on stop
	appendMinutes(3, 6) // written while rlb-stats is down
	run(4)              // resumes after minute 2: minutes 3-4 stored as read, 5 flushed on stop
	run(5)              // nothing new: a restart with no new lines changes nothing

	engine, err := store.NewBolt(dbPath)
	require.NoError(t, err)
	defer engine.Close()
	from, to := time.Date(2026, time.April, 26, 0, 0, 0, 0, time.UTC), time.Date(2026, time.April, 27, 0, 0, 0, 0, time.UTC)
	candles, err := engine.Load(context.Background(), from, to)
	require.NoError(t, err)
	require.Len(t, candles, 6)
	volume := 0
	for m, c := range candles {
		volume += c.Nodes[store.AllNode].Volume
		assert.Equal(t, int64(200), c.Nodes[store.AllNode].Bytes, "minute %d: both lines' bytes, once", m)
	}
	assert.Equal(t, 2, volume, "each of the two listeners counted once")
	assert.Equal(t, 2, candles[1].Nodes[store.AllNode].Volume, "counted when their bytes reached 150, in minute 1")

	records := 0
	require.NoError(t, engine.Records(context.Background(), from, to, func(store.Record) error { records++; return nil }))
	assert.Equal(t, 12, records, "one record per line, none twice")
}
