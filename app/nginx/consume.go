package nginx

import (
	"errors"
	"time"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/rlb-stats/app/store"
)

// Saver persists candles emitted by the aggregator. Mirrors the subset of store.Bolt the
// consumer needs so tests can swap in a stub without the bolt dependency.
type Saver interface {
	SaveMany(candles []store.Candle) error
}

// maxBatch caps how many candles the consumer holds before saving them while it catches up
// on a backlog; it bounds both memory and how many minutes a crash in the middle can lose
const maxBatch = 1000

// Aggregator is the subset of store.Aggregator the consumer uses.
type Aggregator interface {
	Store(store.LogRecord) (store.Candle, bool)
}

// Consume reads lines from in, parses + filters each, and feeds the resulting records
// into agg. When agg emits a candle (on minute boundary), the candle is saved to engine.
// Returns when in is closed, so a Tailer that closes its channel on ctx cancel also
// drains this consumer cleanly.
//
// While more lines are already waiting in in, as when the tailer reads a log written
// before it started, emitted candles are held and saved together, up to maxBatch at a time.
// One transaction per minute costs a disk sync each, which made an import of weeks of
// log take minutes. Once in is drained, each candle is saved as soon as it is emitted.
//
// Parse errors are logged at DEBUG only: a line that fails parse is noise, not a bug
// (misconfigured nginx with the old format produces a steady stream of these until the
// log_format is updated).
func Consume(in <-chan string, filter Filter, agg Aggregator, engine Saver) {
	var pending []store.Candle
	for line := range in {
		if candle, ok := consumeLine(line, filter, agg); ok {
			pending = append(pending, candle)
		}
		if len(pending) > 0 && (len(in) == 0 || len(pending) >= maxBatch) {
			pending = save(engine, pending)
		}
	}
	save(engine, pending)
}

// consumeLine parses and filters one line and feeds it to agg, returning the candle agg
// emits when the line starts a new minute
func consumeLine(line string, filter Filter, agg Aggregator) (store.Candle, bool) {
	p, err := Parse(line)
	if err != nil {
		if errors.Is(err, ErrBadLine) {
			log.Printf("[DEBUG] skip unparseable line: %s", err)
		} else {
			log.Printf("[DEBUG] parse error: %s", err)
		}
		return store.Candle{}, false
	}
	if !filter.Keep(p) {
		return store.Candle{}, false
	}
	return agg.Store(p.ToRecord())
}

// save stores candles in one batch and returns candles emptied for reuse. A failed batch
// is logged and dropped, as a failed single save was: retrying its candles one by one could
// count them twice, because a bolt commit that reports an error may still have been written.
func save(engine Saver, candles []store.Candle) []store.Candle {
	if len(candles) == 0 {
		return candles
	}
	if err := engine.SaveMany(candles); err != nil {
		log.Printf("[WARN] failed to save %d candles from %s to %s: %s", len(candles),
			candles[0].StartMinute.Format(time.RFC3339), candles[len(candles)-1].StartMinute.Format(time.RFC3339), err)
	}
	clear(candles) // drop the saved candles' maps instead of keeping them reachable from the reused array
	return candles[:0]
}
