package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // zone names work without the system zone database, as in a minimal container

	log "github.com/go-pkgz/lgr"
	"github.com/jessevdk/go-flags"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/nginx"
	"github.com/umputun/rlb-stats/app/store"
	"github.com/umputun/rlb-stats/app/useragent"
	"github.com/umputun/rlb-stats/app/web"
)

type opts struct {
	BoltDB    string `long:"bolt" env:"BOLT_FILE" default:"/tmp/rlb-stats.bd" description:"boltdb file path"`
	Port      int    `long:"port" env:"PORT" default:"8080" description:"Web server port"`
	WebappDir string `long:"webapp" env:"WEBAPP" default:"webapp" description:"directory overriding the embedded UI, used if present"`

	FeedURL []string `long:"feed-url" env:"FEED_URL" env-delim:"," description:"podcast RSS feed for episode titles and release times; comma-separated or repeated, the first listed wins"`

	// Nginx tail mode. When NginxLog is set, rlb-stats tails that file and feeds parsed
	// records through the same aggregator and store used by /api/insert. See README for
	// the required log_format directive.
	NginxLog       string        `long:"nginx-log" env:"NGINX_LOG" description:"nginx access log to tail; required log_format in README"`
	NginxMethod    []string      `long:"nginx-method" env:"NGINX_METHOD" env-delim:"," default:"GET" description:"HTTP methods to count; comma-separated or repeated"`
	NginxStatus    []int         `long:"nginx-status" env:"NGINX_STATUS" env-delim:"," default:"200" default:"206" description:"HTTP status codes to count; comma-separated or repeated"`
	NginxPath      []string      `long:"nginx-path" env:"NGINX_PATH" env-delim:"," default:"*.mp3" description:"path globs to count (matched on basename); comma-separated or repeated"`
	NginxHost      []string      `long:"nginx-host" env:"NGINX_HOST" env-delim:"," description:"nginx $http_host allowlist; empty = all hosts; comma-separated or repeated"`
	NginxMinBytes  int64         `long:"nginx-min-bytes" env:"NGINX_MIN_BYTES" default:"1048576" description:"bytes one listener must receive of a file within 24 hours for a download"`
	RecordsKeep    time.Duration `long:"records-keep" env:"RECORDS_KEEP" default:"9600h" description:"how long to keep per-request records, 0 for ever (minute counts are kept regardless)"`
	StreamHost     string        `long:"stream-host" env:"STREAM_HOST" description:"nginx $http_host of the live stream; its requests are listening sessions, not downloads"`
	StreamPath     string        `long:"stream-path" env:"STREAM_PATH" default:"/" description:"request path of the live stream on --stream-host"`
	GeoIPDB        string        `long:"geoip-db" env:"GEOIP_DB" description:"MaxMind DB file (GeoLite2 or DB-IP Lite, country or city edition) to locate nginx clients by"`
	NginxCF        bool          `long:"nginx-cloudflare" env:"NGINX_CLOUDFLARE" description:"take client IP and country from Cloudflare's headers; only for nginx reachable through Cloudflare alone"`
	NginxFromStart bool          `long:"nginx-from-start" env:"NGINX_FROM_START" description:"with no saved read position for the log, read it from its beginning instead of its end"`

	TimeZone string `long:"time-zone" env:"STATS_TIME_ZONE" default:"UTC" description:"time zone of the days, hours and times the pages show, such as UTC or Europe/Moscow"`

	Dbg bool `long:"dbg" env:"DEBUG" description:"debug mode"`
}

var revision string

func main() {
	var opts opts
	if _, err := flags.Parse(&opts); err != nil {
		os.Exit(1)
	}

	log.Setup(log.Msec, log.LevelBraces)
	if opts.Dbg {
		log.Setup(log.Debug, log.CallerFile, log.Msec, log.LevelBraces)
	}

	if revision == "" {
		revision = "unknown"
	}
	log.Printf("rlb-stats %s", revision)

	zone, err := time.LoadLocation(opts.TimeZone)
	if err != nil {
		log.Fatalf("[ERROR] unknown time zone %q: %v", opts.TimeZone, err)
	}

	// validate the filter before opening the DB or signal handler so a bad flag combination
	// fails fast without having to tear anything down. nil filter is only used when
	// opts.NginxLog is set; the branch below guards that.
	var filter nginx.Filter
	if opts.NginxLog != "" {
		filter, err = nginx.NewFilter(opts.NginxMethod, opts.NginxStatus, opts.NginxPath, opts.NginxHost)
		if err != nil {
			log.Fatalf("[ERROR] invalid nginx filter: %v", err)
		}
	}

	storage := getEngine(opts.BoltDB)
	aggregator := &store.Aggregator{}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	var tailWG sync.WaitGroup
	var geoCredit geo.Credit // shown on the dashboard under the countries the database located
	keep := recordsRetention(opts.RecordsKeep)
	if opts.NginxLog != "" {
		log.Printf("[INFO] tailing nginx access log %s (methods=%v status=%v path=%v host=%v)",
			opts.NginxLog, opts.NginxMethod, opts.NginxStatus, opts.NginxPath, opts.NginxHost)

		// the database opens before the tailer can store a first read position, so a bad path
		// stops the start without leaving one behind
		locate, credit, err := openGeoIP(opts.GeoIPDB)
		if err != nil {
			log.Fatalf("[ERROR] can't open the geoip database %s: %v", opts.GeoIPDB, err)
		}
		geoCredit = credit
		tailer, logKey := newTailer(storage, opts.NginxLog, opts.NginxFromStart)
		consumer, err := newConsumer(storage, filter, logKey, opts.NginxMinBytes, opts.NginxCF, locate)
		if err != nil {
			log.Fatalf("[ERROR] can't set up the nginx consumer: %v", err)
		}
		if opts.StreamHost != "" {
			consumer.Stream = nginx.Stream{Host: opts.StreamHost, Path: opts.StreamPath}
			log.Printf("[INFO] live stream at %s%s, kept as listening sessions", opts.StreamHost, opts.StreamPath)
		}
		// the first pass runs after the windows are restored from the records and before the
		// consumer writes new ones
		pruneRecords(storage, keep, true)
		lines := make(chan nginx.Line, 256)
		tailWG.Add(2)
		go func() {
			defer tailWG.Done()
			tailer.Run(ctx, lines)
		}()
		go func() {
			defer tailWG.Done()
			consumer.Run(lines)
		}()
	} else {
		// records stay in the store when nginx tailing is turned off, and so does their retention
		pruneRecords(storage, keep, false)
	}
	tailWG.Go(func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pruneRecords(storage, keep, opts.NginxLog != "")
			}
		}
	})

	webServer := web.Server{
		Engine:     storage,
		Aggregator: aggregator,
		Port:       opts.Port,
		Version:    revision,
		WebappDir:  opts.WebappDir,
		GeoCredit:  geoCredit,
		Location:   zone,
	}
	if opts.NginxLog != "" {
		webServer.Records, webServer.Places, webServer.RecordPages = storage, storage, storage // request records are kept in nginx tail mode only
	}
	if urls := feed.CleanURLs(opts.FeedURL); len(urls) > 0 {
		releases := &feed.Feed{URLs: urls}
		go releases.Run(ctx)
		webServer.Releases = releases
		log.Printf("[INFO] episode titles from %d podcast feeds", len(urls))
	}
	if opts.NginxLog != "" && opts.StreamHost != "" {
		webServer.Sessions, webServer.RecordsKeep = storage, keep
	}
	runErr := webServer.Run(ctx)
	if runErr != nil {
		log.Printf("[ERROR] web server failed, %v", runErr)
	}
	// Run returns on a signal or on a server failure; cancel in both cases so the tailer stops
	cancel()

	// shutdown ordering closes the race the tailer would otherwise leak: wait for the
	// tailer to close its lines channel and for the consumer to drain it, THEN flush
	// the aggregator so no in-flight record is lost on SIGTERM.
	tailWG.Wait()

	if candle, ok := aggregator.Flush(); ok {
		if err := storage.Save(candle); err != nil {
			log.Printf("[WARN] failed to save flushed candle, %s", err)
		} else {
			log.Printf("[INFO] flushed aggregator candle on shutdown")
		}
	}
	if err := storage.Close(); err != nil {
		log.Printf("[WARN] failed to close bolt, %s", err)
	}
	if runErr != nil {
		os.Exit(1)
	}
	log.Printf("[INFO] rlb-stats terminated")
}

// newTailer sets up the tailer for logPath to resume where the last run stopped, using the
// read position stored under the log's absolute path, which it also returns as the key for
// new positions. With no stored position the tailer starts at the end of the log, or at its
// beginning when fromStart is set, and that position is stored at once, so a crash before
// the first save neither skips what nginx writes meanwhile nor loses the log to a rotation.
// A log that does not exist yet is read from its beginning once it appears, since all of it
// is new.
func newTailer(storage tailStore, logPath string, fromStart bool) (nginx.Tailer, string) {
	key, err := filepath.Abs(logPath)
	if err != nil {
		key = logPath
	}
	tailer := nginx.Tailer{Path: logPath, FromStart: fromStart}
	pos, ok, err := storage.TailPosition(key)
	switch {
	case err != nil:
		log.Printf("[WARN] can't read the saved position of %s, starting as if there were none: %v", key, err)
	case ok:
		log.Printf("[INFO] resuming %s at offset %d (inode %d)", key, pos.Offset, pos.Inode)
		tailer.Start = &pos
	default:
		start, err := nginx.EndPosition(logPath)
		if errors.Is(err, fs.ErrNotExist) {
			log.Printf("[INFO] %s does not exist yet, it will be read from its beginning once it appears", key)
			tailer.FromStart = true
			break
		}
		if err != nil {
			log.Printf("[WARN] can't read %s yet, it will be read from its %s once it can: %v", key,
				map[bool]string{true: "beginning", false: "end"}[fromStart], err)
			break
		}
		if fromStart {
			log.Printf("[INFO] no saved position for %s, reading it from the beginning", key)
			start.Offset = 0
		}
		// the stored copy gets its own time; this one too, so rotated files from before the
		// start are not taken for ones written since
		start.SavedAt = time.Now()
		if err := storage.SaveMany(nil, key, start); err != nil {
			log.Printf("[WARN] can't save the starting position of %s: %v", key, err)
		}
		tailer.Start = &start
	}
	return tailer, key
}

// tailStore is the part of the store newTailer uses
type tailStore interface {
	TailPosition(logPath string) (store.TailPosition, bool, error)
	SaveMany(candles []store.Candle, logPath string, pos store.TailPosition) error
}

// newConsumer sets up the nginx consumer: the tailer's own aggregator, so candles saved by
// /api/insert never carry tailed records past the stored position; a counter with the open
// 24-hour windows of the last run restored from its records; listener ids keyed with the
// store's secret; app names from the user-agent list; and country and city from locate,
// when it is not nil
func newConsumer(storage *store.Bolt, filter nginx.Filter, logKey string, minBytes int64,
	cloudflare bool, locate func(ip string) geo.Location) (*nginx.Consumer, error) {
	key, err := storage.ListenerKey()
	if err != nil {
		return nil, fmt.Errorf("listener key: %w", err)
	}
	classifier, err := useragent.New()
	if err != nil {
		return nil, fmt.Errorf("user-agent list: %w", err)
	}
	counter := &nginx.Counter{MinBytes: minBytes}
	restored, err := nginx.RestoreCounter(context.Background(), storage, counter)
	if err != nil {
		return nil, fmt.Errorf("restore counting windows: %w", err)
	}
	if restored > 0 {
		log.Printf("[INFO] restored the counting windows of %d requests from the last 24 hours", restored)
	}
	c := &nginx.Consumer{
		Filter:     filter,
		Agg:        &store.Aggregator{},
		Engine:     storage,
		LogPath:    logKey,
		Counter:    counter,
		Listener:   listenerID(key),
		Classify:   classifier.Classify,
		Cloudflare: cloudflare,
		Locate:     locate,
	}
	return c, nil
}

// openGeoIP opens the database at path and returns its lookup and the credit its licence
// asks for, or a nil lookup for an empty path
func openGeoIP(path string) (func(ip string) geo.Location, geo.Credit, error) {
	if path == "" {
		return nil, geo.Credit{}, nil
	}
	db, err := geo.Open(path)
	if err != nil {
		return nil, geo.Credit{}, err
	}
	log.Printf("[INFO] locating clients with %s", path)
	return db.Lookup, db.Credit(), nil
}

// listenerID returns a function that maps a client IP and user agent to a short keyed hash,
// stable while the key is, from which neither can be recovered
func listenerID(key []byte) func(ip, userAgent string) string {
	return func(ip, userAgent string) string {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(ip))
		_, _ = mac.Write([]byte{0})
		_, _ = mac.Write([]byte(userAgent))
		return hex.EncodeToString(mac.Sum(nil)[:8])
	}
}

// recordsRetention returns how long request records are kept: keep, but at least two days,
// since a restart rebuilds the last day's counting windows from them; 0 keeps them for ever
func recordsRetention(keep time.Duration) time.Duration {
	if minKeep := 2 * nginx.CountWindow; keep > 0 && keep < minKeep {
		log.Printf("[WARN] --records-keep %s is shorter than %s, which restarts need to keep counting right; keeping %s",
			keep, minKeep, minKeep)
		return minKeep
	}
	return keep
}

// pruneRecords deletes the request records older than keep; keep 0 deletes none. While nginx
// is tailed it also spares the two days before the newest record, which a restart rebuilds
// the counting windows from, whatever the wall clock says after a long outage.
func pruneRecords(storage *store.Bolt, keep time.Duration, tailing bool) {
	if keep <= 0 {
		return
	}
	cutoff := time.Now().Add(-keep)
	if tailing {
		minKeep := 2 * nginx.CountWindow
		if last, ok, err := storage.LastRecordEnd(); err == nil && ok && last.Add(-minKeep).Before(cutoff) {
			cutoff = last.Add(-minKeep)
		}
	}
	if n, err := storage.PruneRecords(cutoff); err != nil {
		log.Printf("[WARN] failed to delete old request records: %v", err)
	} else if n > 0 {
		log.Printf("[INFO] deleted %d request records older than %s", n, cutoff.Format(time.RFC3339))
	}
}

func getEngine(boltFile string) *store.Bolt {
	storage, err := store.NewBolt(boltFile)
	if err != nil {
		log.Fatalf("[ERROR] can't open db, %v", err)
	}
	return storage
}
