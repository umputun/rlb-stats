package nginx

import (
	"errors"
	"time"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
	"github.com/umputun/rlb-stats/app/useragent"
)

// Saver persists what the consumer produces. Mirrors the subset of store.Bolt the consumer
// needs so tests can swap in a stub without the bolt dependency.
type Saver interface {
	SaveBatch(b store.Batch) error
}

// maxBatch caps how many candles the consumer holds before saving them while it catches up
// on a backlog; it bounds both memory and how many minutes a crash in the middle can lose
const maxBatch = 1000

// Aggregator is the subset of store.Aggregator the consumer uses.
type Aggregator interface {
	Store(store.LogRecord) (store.Candle, bool)
	Flush() (store.Candle, bool)
}

// Consumer turns tailed log lines into request records, counted downloads and minute candles
type Consumer struct {
	Filter  Filter
	Agg     Aggregator
	Engine  Saver
	LogPath string   // names the log in the store's position records; empty records no position
	Counter *Counter // applies the counting rule; nil means a Counter with the default threshold

	// Listener turns a client IP and user agent into the id records keep instead of the IP,
	// a keyed hash in production; nil keeps the IP
	Listener func(ip, userAgent string) string
	// Classify names the app behind a user agent; nil leaves records without one
	Classify func(userAgent string) useragent.Agent
	// Cloudflare takes the client IP and country from Cloudflare's headers, for nginx behind
	// Cloudflare; without it the client IP is $remote_addr and the country comes only from Locate
	Cloudflare bool
	// Locate finds the country and city of a client IP. Its country takes precedence over
	// Cloudflare's, so country and city come from one source; Cloudflare's fills in where
	// the database has none, and is kept when Cloudflare logged no client IP, since the
	// lookup would then locate its edge server. nil leaves the city empty and the country
	// to Cloudflare.
	Locate func(ip string) geo.Location
}

// Run reads lines from in until it is closed, as a Tailer closes it on ctx cancel. Each line
// that parses and passes the filter becomes a record; the counter decides whether it makes a
// download, and the aggregator sums both into minute candles. Before returning it flushes the
// aggregator and saves what it held.
//
// While more lines are already waiting in in, as when the tailer reads a log written
// before it started, emitted candles are held and saved together, up to maxBatch at a time.
// One transaction per minute costs a disk sync each, which made an import of weeks of
// log take minutes. Once in is drained, each candle is saved as soon as it is emitted.
//
// A minute's records are saved with its candle, and with a non-empty LogPath every save also
// records the position of the first line not in a saved candle yet, so a restart can resume
// there without losing or counting twice the lines written while rlb-stats was down.
//
// Parse errors are logged at DEBUG only: a line that fails parse is noise, not a bug
// (misconfigured nginx with the old format produces a steady stream of these until the
// log_format is updated).
func (c *Consumer) Run(in <-chan Line) {
	if c.Counter == nil {
		c.Counter = &Counter{}
	}
	b := &batch{engine: c.Engine, logPath: c.LogPath}
	var minute []store.Record // records of the minute the aggregator holds
	var prev Line             // the last line read; prev.End is where the line being read starts
	for line := range in {
		rec, lr, ok := c.consumeLine(line.Text)
		if ok {
			if candle, emitted := c.Agg.Store(lr); emitted {
				// the candle holds every line before this one, which starts the minute the
				// aggregator holds now. Before the first line there is no position.
				if prev.End > 0 {
					b.add(candle, minute, store.TailPosition{Inode: prev.Inode, Offset: prev.End, Head: prev.Head})
				} else {
					b.candles, b.records = append(b.candles, candle), append(b.records, minute...)
				}
				minute = nil
			}
			minute = append(minute, rec)
		}
		prev = line
		if len(b.candles) > 0 && (len(in) == 0 || len(b.candles) >= maxBatch) {
			b.save()
		}
	}
	// the tailer has stopped, so what the aggregator holds now covers every line read
	if prev.End > 0 {
		candle, ok := c.Agg.Flush()
		pos := store.TailPosition{Inode: prev.Inode, Offset: prev.End, Head: prev.Head}
		if ok {
			b.add(candle, minute, pos)
		} else {
			b.pos, b.moved = pos, true
		}
	}
	b.save()
}

// consumeLine parses and filters one line, builds its request record and lets the counter
// decide whether it makes a download
func (c *Consumer) consumeLine(line string) (store.Record, store.LogRecord, bool) {
	p, err := Parse(line)
	if err != nil {
		if errors.Is(err, ErrBadLine) {
			log.Printf("[DEBUG] skip unparseable line: %s", err)
		} else {
			log.Printf("[DEBUG] parse error: %s", err)
		}
		return store.Record{}, store.LogRecord{}, false
	}
	if c.Cloudflare {
		p = p.TrustCloudflare()
	}
	if !c.Filter.Keep(p) {
		return store.Record{}, store.LogRecord{}, false
	}
	var city string
	// behind Cloudflare without CF-Connecting-IP the client IP is the edge server's, so its
	// location would replace the visitor's country from CF-IPCountry
	if c.Locate != nil && (!c.Cloudflare || p.CFConnectingIP != "") {
		if loc := c.Locate(p.ClientIP); loc.Country != "" {
			p.Country, city = loc.Country, loc.City
		}
	}
	rec := store.Record{End: p.Date, Timed: p.Timed, Duration: p.Duration.Milliseconds(), File: p.Path, Host: p.Host,
		Status: p.Status, Bytes: p.Bytes, Range: p.Range, Listener: p.ClientIP, Country: p.Country, City: city}
	if c.Listener != nil {
		rec.Listener = c.Listener(p.ClientIP, p.UserAgent)
	}
	if c.Classify != nil {
		a := c.Classify(p.UserAgent)
		rec.App, rec.Kind, rec.Device = a.Name, string(a.Kind), a.Category
	}
	rec.Counted = c.Counter.Count(&rec)
	lr := p.ToRecord()
	lr.Decided, lr.Counted = true, rec.Counted
	return rec, lr, true
}

// batch holds emitted candles and their records until they are saved, with the log
// position they reach
type batch struct {
	engine  Saver
	logPath string
	candles []store.Candle
	records []store.Record
	pos     store.TailPosition // position reached by the newest candle held
	moved   bool               // pos changed since the last save
}

func (b *batch) add(c store.Candle, records []store.Record, pos store.TailPosition) {
	b.candles = append(b.candles, c)
	b.records = append(b.records, records...)
	b.pos, b.moved = pos, true
}

// save stores the held candles, records and the position they reach in one transaction. A
// failed batch is logged and dropped, as a failed single save was: retrying it could count
// it twice, because a bolt commit that reports an error may still have been written. The
// position is not recorded either, so if rlb-stats restarts before the next successful save
// it reads those lines again.
func (b *batch) save() {
	if len(b.candles) == 0 && len(b.records) == 0 && (!b.moved || b.logPath == "") {
		return
	}
	logPath := b.logPath
	if !b.moved {
		logPath = "" // candles that reach no new position leave the stored one as it is
	}
	err := b.engine.SaveBatch(store.Batch{Candles: b.candles, Records: b.records, LogPath: logPath, Pos: b.pos})
	if err != nil {
		if len(b.candles) > 0 {
			log.Printf("[WARN] failed to save %d candles from %s to %s: %s", len(b.candles),
				b.candles[0].StartMinute.Format(time.RFC3339), b.candles[len(b.candles)-1].StartMinute.Format(time.RFC3339), err)
		} else {
			log.Printf("[WARN] failed to save the read position of %s: %s", b.logPath, err)
		}
	}
	clear(b.candles) // drop the saved candles' maps instead of keeping them reachable from the reused array
	b.candles, b.records, b.moved = b.candles[:0], nil, false
}
