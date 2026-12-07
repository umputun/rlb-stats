package nginx

import (
	"context"
	"fmt"
	"time"

	"github.com/umputun/rlb-stats/app/store"
)

// CountWindow is how long one listener's requests for one file add up to one download,
// from the first request that counts towards it
const CountWindow = 24 * time.Hour

// DefaultMinBytes is the audio a download needs: one minute of 128 kbit/s MP3 is about
// 0.94 MiB, rounded up to a MiB
const DefaultMinBytes = 1 << 20

// Counter applies the counting rule of the IAB Podcast Measurement Technical Guidelines v2.2
// (5.4.1 to 5.4.4) to request records: at most one download per listener (IP and user agent)
// and file within a rolling 24-hour window that starts with the first request counting
// towards it, counted once the window's requests have transferred at least MinBytes.
// Probes for the first two bytes do not start a window. Not safe for concurrent use.
type Counter struct {
	MinBytes int64
	windows  map[windowKey]*window
	swept    time.Time
}

type windowKey struct{ listener, file string }

type window struct {
	start   time.Time
	bytes   int64
	counted bool
}

// Count adds r to its listener's window for the file, records in r how far into the window it
// falls, and reports whether r is the request that makes the window a download. r.End is the
// request's time; records must come in roughly ascending time.
func (c *Counter) Count(r *store.Record) bool {
	if c.windows == nil {
		c.windows = map[windowKey]*window{}
	}
	c.sweep(r.End)
	if r.Range == "bytes=0-1" {
		return false // a client checking the file exists or its size, not a play
	}
	k := windowKey{listener: r.Listener, file: r.File}
	w, ok := c.windows[k]
	if !ok || r.End.Sub(w.start) >= CountWindow {
		w = &window{start: r.End}
		c.windows[k] = w
	}
	r.WindowAge = r.End.Sub(w.start).Milliseconds()
	w.bytes += r.Bytes
	if w.counted || w.bytes < c.minBytes() {
		return false
	}
	w.counted = true
	return true
}

// Restore rebuilds a window from a record already counted, as stored, without counting it
// again, so a restart continues the windows the last run had open. The window starts where
// the record says it did. A listener's windows for a file start at least a day apart, so a
// start within half a day of the held one is the same window whatever the rounding of the
// stored age; a record of an older window than the one held is ignored.
func (c *Counter) Restore(r store.Record) {
	if c.windows == nil {
		c.windows = map[windowKey]*window{}
	}
	if r.Range == "bytes=0-1" || r.Stream {
		return
	}
	start := r.End.Add(-time.Duration(r.WindowAge) * time.Millisecond)
	k := windowKey{listener: r.Listener, file: r.File}
	w, ok := c.windows[k]
	switch {
	case !ok || start.Sub(w.start) >= CountWindow/2:
		w = &window{start: start}
		c.windows[k] = w
	case w.start.Sub(start) >= CountWindow/2:
		return
	}
	w.bytes += r.Bytes
	w.counted = w.counted || r.Counted
}

func (c *Counter) minBytes() int64 {
	if c.MinBytes <= 0 {
		return DefaultMinBytes
	}
	return c.MinBytes
}

// sweep drops the windows that ended before now, at most once a minute, so the map holds
// only the last day's listeners
func (c *Counter) sweep(now time.Time) {
	if now.Sub(c.swept) < time.Minute {
		return
	}
	c.swept = now
	for k, w := range c.windows {
		if now.Sub(w.start) >= CountWindow {
			delete(c.windows, k)
		}
	}
}

// RecordSource is the part of the store RestoreCounter reads
type RecordSource interface {
	LastRecordEnd() (time.Time, bool, error)
	Records(ctx context.Context, from, to time.Time, fn func(store.Record) error) error
}

// RestoreCounter replays the records of the 24 hours before the newest one into c, so a
// restart continues the windows the last run had open instead of counting their listeners
// again. Every request of a window still open at the newest record ended within those 24
// hours, since the window opened after their start. It returns how many records it replayed.
func RestoreCounter(ctx context.Context, src RecordSource, c *Counter) (int, error) {
	last, ok, err := src.LastRecordEnd()
	if err != nil || !ok {
		return 0, err
	}
	n := 0
	err = src.Records(ctx, last.Add(-CountWindow), last.Add(time.Nanosecond), func(r store.Record) error {
		c.Restore(r)
		n++
		return nil
	})
	if err != nil {
		return n, fmt.Errorf("replay records: %w", err)
	}
	return n, nil
}
