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
	SaveMany(candles []store.Candle, logPath string, pos store.TailPosition) error
}

// maxBatch caps how many candles the consumer holds before saving them while it catches up
// on a backlog; it bounds both memory and how many minutes a crash in the middle can lose
const maxBatch = 1000

// Aggregator is the subset of store.Aggregator the consumer uses.
type Aggregator interface {
	Store(store.LogRecord) (store.Candle, bool)
	Flush() (store.Candle, bool)
}

// Consume reads lines from in, parses + filters each, and feeds the resulting records
// into agg. When agg emits a candle (on minute boundary), the candle is saved to engine.
// Returns when in is closed, so a Tailer that closes its channel on ctx cancel also
// drains this consumer cleanly; before returning it flushes agg and saves what it held.
//
// While more lines are already waiting in in, as when the tailer reads a log written
// before it started, emitted candles are held and saved together, up to maxBatch at a time.
// One transaction per minute costs a disk sync each, which made an import of weeks of
// log take minutes. Once in is drained, each candle is saved as soon as it is emitted.
//
// With a non-empty logPath every save also records, under that path, the position of the
// first line whose record is not in a saved candle yet, so a restart can resume there
// without losing or counting twice the lines written while rlb-stats was down.
//
// Parse errors are logged at DEBUG only: a line that fails parse is noise, not a bug
// (misconfigured nginx with the old format produces a steady stream of these until the
// log_format is updated).
func Consume(in <-chan Line, filter Filter, agg Aggregator, engine Saver, logPath string) {
	b := &batch{engine: engine, logPath: logPath}
	var prev Line // the last line read; prev.End is where the line being read starts
	for line := range in {
		if candle, ok := consumeLine(line.Text, filter, agg); ok {
			// the candle holds the records of every line before this one; this line starts
			// the minute the aggregator holds now. Before the first line there is no position.
			if prev.End > 0 {
				b.add(candle, store.TailPosition{Inode: prev.Inode, Offset: prev.End, Head: prev.Head})
			} else {
				b.candles = append(b.candles, candle)
			}
		}
		prev = line
		if len(b.candles) > 0 && (len(in) == 0 || len(b.candles) >= maxBatch) {
			b.save()
		}
	}
	// the tailer has stopped, so what the aggregator holds now covers every line read
	if prev.End > 0 {
		candle, ok := agg.Flush()
		pos := store.TailPosition{Inode: prev.Inode, Offset: prev.End, Head: prev.Head}
		if ok {
			b.add(candle, pos)
		} else {
			b.pos, b.moved = pos, true
		}
	}
	b.save()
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

// batch holds emitted candles until they are saved, with the log position they reach
type batch struct {
	engine  Saver
	logPath string
	candles []store.Candle
	pos     store.TailPosition // position reached by the newest candle held
	moved   bool               // pos changed since the last save
}

func (b *batch) add(c store.Candle, pos store.TailPosition) {
	b.candles = append(b.candles, c)
	b.pos, b.moved = pos, true
}

// save stores the held candles and the position they reach in one transaction. A failed
// batch is logged and dropped, as a failed single save was: retrying its candles could
// count them twice, because a bolt commit that reports an error may still have been
// written. The position is not recorded either, so if rlb-stats restarts before the next
// successful save it reads those lines again.
func (b *batch) save() {
	if len(b.candles) == 0 && (!b.moved || b.logPath == "") {
		return
	}
	logPath := b.logPath
	if !b.moved {
		logPath = "" // candles that reach no new position leave the stored one as it is
	}
	if err := b.engine.SaveMany(b.candles, logPath, b.pos); err != nil {
		if len(b.candles) > 0 {
			log.Printf("[WARN] failed to save %d candles from %s to %s: %s", len(b.candles),
				b.candles[0].StartMinute.Format(time.RFC3339), b.candles[len(b.candles)-1].StartMinute.Format(time.RFC3339), err)
		} else {
			log.Printf("[WARN] failed to save the read position of %s: %s", b.logPath, err)
		}
	}
	clear(b.candles) // drop the saved candles' maps instead of keeping them reachable from the reused array
	b.candles, b.moved = b.candles[:0], false
}
