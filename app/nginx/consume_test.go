package nginx

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// recordingEngine records what the consumer saves. A batch holding a candle for failMinute
// fails as a whole, the way a bolt transaction does.
type recordingEngine struct {
	mu         sync.Mutex
	saved      []store.Candle
	batches    []int // size of each SaveMany call, failed ones included
	failMinute time.Time
}

func (r *recordingEngine) SaveMany(cs []store.Candle) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batches = append(r.batches, len(cs))
	for _, c := range cs {
		if !r.failMinute.IsZero() && c.StartMinute.Equal(r.failMinute) {
			return errors.New("boom")
		}
	}
	r.saved = append(r.saved, cs...)
	return nil
}

// minuteLine is a valid log line for /a.mp3 from ip, m minutes after 21:00:30 UTC on 26 April 2026
func minuteLine(m int, ip string) string {
	ts := time.Date(2026, time.April, 26, 21, 0, 30, 0, time.UTC).Add(time.Duration(m) * time.Minute)
	return fmt.Sprintf(`%s - - [%s] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`, ip, ts.Format(timeLayout))
}

func TestConsumeFiltersAndSaves(t *testing.T) {
	// three valid lines: two different minutes. default filter (GET-only, no status/path
	// restriction here) accepts all three. The aggregator emits a candle at the minute
	// boundary, which must land in the engine.
	line1 := `10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`
	line2 := `10.0.0.2 - - [26/Apr/2026:21:52:45 +0000] "GET /a.mp3 HTTP/2.0" 200 200 "cdn" "-" "x" https "-" "-" "-"`
	line3 := `10.0.0.3 - - [26/Apr/2026:21:53:01 +0000] "GET /b.mp3 HTTP/2.0" 200 300 "cdn" "-" "x" https "-" "-" "-"`

	in := make(chan string, 4)
	in <- line1
	in <- line2
	in <- line3
	close(in)

	agg := &store.Aggregator{}
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)

	Consume(in, filter, agg, engine)

	// after the minute changed from 21:52 → 21:53 the aggregator emits the 21:52 candle
	require.Len(t, engine.saved, 1, "one minute-boundary candle landed in the engine")
	c := engine.saved[0]
	assert.True(t, c.StartMinute.Equal(time.Date(2026, time.April, 26, 21, 52, 0, 0, time.UTC)),
		"candle minute is 21:52 UTC")
	assert.Equal(t, 2, c.Nodes["all"].Volume, "two 21:52 downloads")
	assert.Equal(t, int64(300), c.Nodes["all"].Bytes, "100+200 bytes")
}

func TestConsumeDropsBadLines(t *testing.T) {
	// a mix of good and bad lines: bad ones are logged + skipped, good ones are counted
	in := make(chan string, 3)
	in <- "not an nginx line"
	in <- `10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`
	in <- `10.0.0.2 - - [26/Apr/2026:21:53:30 +0000] "GET /a.mp3 HTTP/2.0" 200 50 "cdn" "-" "x" https "-" "-" "-"`
	close(in)

	agg := &store.Aggregator{}
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	Consume(in, filter, agg, engine)

	require.Len(t, engine.saved, 1, "the bad line is skipped, only the good 21:52 line landed in the emitted candle")
	assert.Equal(t, 1, engine.saved[0].Nodes["all"].Volume)
}

func TestConsumeAppliesFilter(t *testing.T) {
	// default filter: GET only, status 200,206, *.mp3. A 304 html hit and an api json
	// hit must be dropped; the one mp3 line is kept.
	in := make(chan string, 4)
	in <- `10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /p/foo HTTP/2.0" 304 0 "radio-t.com" "-" "x" https "-" "-" "-"`
	in <- `10.0.0.2 - - [26/Apr/2026:21:52:31 +0000] "GET /site-api/last/1 HTTP/2.0" 200 100 "radio-t.com" "-" "x" https "-" "-" "-"`
	in <- `10.0.0.3 - - [26/Apr/2026:21:52:32 +0000] "GET /rt.mp3 HTTP/2.0" 206 999 "cdn" "-" "x" https "-" "-" "-"`
	in <- `10.0.0.4 - - [26/Apr/2026:21:53:00 +0000] "GET /other.mp3 HTTP/2.0" 200 123 "cdn" "-" "x" https "-" "-" "-"` // triggers minute flush
	close(in)

	agg := &store.Aggregator{}
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, []int{200, 206}, []string{"*.mp3"}, nil)
	require.NoError(t, err)
	Consume(in, filter, agg, engine)

	require.Len(t, engine.saved, 1)
	c := engine.saved[0]
	assert.Equal(t, 1, c.Nodes["all"].Volume, "only the mp3 206 line passed the filter")
	assert.Equal(t, int64(999), c.Nodes["all"].Bytes)
}

func TestConsumeContinuesOnSaveError(t *testing.T) {
	// unbuffered, so each minute is saved on its own: saving 21:52 fails, 21:53 still lands
	in := make(chan string)
	engine := &recordingEngine{failMinute: time.Date(2026, time.April, 26, 21, 52, 0, 0, time.UTC)}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		Consume(in, filter, &store.Aggregator{}, engine)
		close(done)
	}()
	in <- `10.0.0.1 - - [26/Apr/2026:21:52:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"`
	in <- `10.0.0.2 - - [26/Apr/2026:21:53:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"` // 21:52 saved, fails
	in <- `10.0.0.3 - - [26/Apr/2026:21:54:30 +0000] "GET /a.mp3 HTTP/2.0" 200 100 "cdn" "-" "x" https "-" "-" "-"` // 21:53 saved
	close(in)
	<-done

	require.Len(t, engine.saved, 1, "one save failed, one succeeded; consumer kept running")
	assert.Equal(t, []int{1, 1}, engine.batches, "the failed minute is not saved again")
	assert.True(t, engine.saved[0].StartMinute.Equal(time.Date(2026, time.April, 26, 21, 53, 0, 0, time.UTC)),
		"the saved candle is the 21:53 one (the 21:52 Save failed)")
}

func TestConsumeBatchesBacklog(t *testing.T) {
	tests := []struct {
		name        string
		minutes     int
		wantBatches []int
	}{
		{name: "backlog of a few minutes is one batch", minutes: 5, wantBatches: []int{4}},
		{name: "backlog over maxBatch is split", minutes: maxBatch + 501, wantBatches: []int{maxBatch, 500}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// every line is queued before Consume starts, as when the tailer reads an existing log
			in := make(chan string, tc.minutes)
			for m := range tc.minutes {
				in <- minuteLine(m, "10.0.0.1")
			}
			close(in)
			engine := &recordingEngine{}
			filter, err := NewFilter(nil, nil, nil, nil)
			require.NoError(t, err)
			Consume(in, filter, &store.Aggregator{}, engine)

			assert.Equal(t, tc.wantBatches, engine.batches)
			require.Equal(t, tc.minutes-1, len(engine.saved), "every minute but the last, which the aggregator still holds")
			for i, c := range engine.saved {
				assert.Equal(t, 1, c.Nodes["all"].Volume, "minute %d", i)
			}
		})
	}
}

func TestConsumeSavesEachCandleWhenCaughtUp(t *testing.T) {
	// an unbuffered channel never has a line waiting, as when tailing a live log: each candle is
	// saved as soon as the aggregator emits it, without waiting for more
	in := make(chan string)
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		Consume(in, filter, &store.Aggregator{}, engine)
		close(done)
	}()
	for m := range 4 {
		in <- minuteLine(m, "10.0.0.1")
	}
	close(in)
	<-done
	assert.Equal(t, []int{1, 1, 1}, engine.batches)
	assert.Len(t, engine.saved, 3)
}

func TestConsumeSavesBacklogBeforeMoreLinesArrive(t *testing.T) {
	// the backlog ends on a line that emits no candle (a second line in the last minute), and
	// the log then goes quiet with the channel still open: the held candles must be saved
	// without waiting for the next minute's line
	in := make(chan string, 8)
	for m := range 5 {
		in <- minuteLine(m, "10.0.0.1")
	}
	in <- minuteLine(4, "10.0.0.2")
	engine := &recordingEngine{}
	filter, err := NewFilter(nil, nil, nil, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		Consume(in, filter, &store.Aggregator{}, engine)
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
