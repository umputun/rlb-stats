package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/go-pkgz/lgr"
	"github.com/go-pkgz/rest"
	"github.com/go-pkgz/rest/logger"
	"github.com/go-pkgz/routegroup"

	"github.com/umputun/rlb-stats/app/feed"
	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
)

// LogAggregator buffers log records and emits minute candles
type LogAggregator interface {
	Store(store.LogRecord) (store.Candle, bool)
}

// Server is a web-server for rlb-stats REST API and UI
type Server struct {
	Engine      store.Engine
	Aggregator  LogAggregator
	Port        int
	Version     string
	WebappDir   string           // optional directory with templates/ and static/ overriding the embedded UI
	GeoCredit   geo.Credit       // attribution the GeoIP database's licence asks for, shown under Top Countries
	Sessions    SessionSource    // live stream sessions; nil leaves out the Live Stream section
	Records     RecordSource     // request records; nil leaves the listener figures out of the episode page
	Releases    ReleaseSource    // podcast feed episodes; nil leaves titles and release lines out
	Places      PlaceSource      // where counted downloads came from; nil leaves out Top Cities and the map's points
	RecordPages RecordPager      // request records for GET /api/records; nil answers it with 404
	RecordsKeep time.Duration    // how long request records are kept, 0 for ever; sessions older are gone
	Location    *time.Location   // time zone of every day, hour and time the pages show; nil for UTC
	address     string           // set only in tests
	now         func() time.Time // set only in tests; time.Now when nil
	templates   *template.Template

	listeners  sharedCache[*ListenerData] // listener figures of the episode pages
	cities     sharedCache[*CityData]     // Top Cities of each period
	mapOnce    sync.Once
	mapCodeSet map[string]bool // see mapCodes
}

// Run starts a web-server and blocks until ctx is cancelled, then shuts down gracefully.
// It returns an error if the server fails to listen or stops serving before ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	log.Printf("[INFO] activate web server on port %v", s.Port)
	srv := http.Server{
		Addr:              fmt.Sprintf("%v:%v", s.address, s.Port),
		Handler:           s.routes(),
		ReadHeaderTimeout: time.Second * 5,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server on port %d: %w", s.Port, err)
	case <-ctx.Done():
	}
	log.Printf("[INFO] shutting down http server")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("[WARN] http server shutdown error, %s", err)
	}
	return nil
}

// badRequestError indicates a client input error (invalid query parameters, etc.)
type badRequestError struct{ msg string }

func (e *badRequestError) Error() string { return e.msg }

// periodAll is the period selector that spans the whole store via TimeRange, and period24h
// the default
const (
	periodAll = "all"
	period24h = "24h"
)

// validPeriods maps period parameter values to their durations
var validPeriods = map[string]time.Duration{
	"1h":      time.Hour,
	"12h":     12 * time.Hour,
	period24h: 24 * time.Hour,
	"10d":     10 * 24 * time.Hour,
	"30d":     30 * 24 * time.Hour,
	"90d":     90 * 24 * time.Hour,
	"1y":      365 * 24 * time.Hour,
	periodAll: 0, // special case, uses TimeRange
}

// uiFS opens a WebappDir subdirectory as a filesystem confined to it, letting a mounted
// directory override the UI compiled into the binary. os.OpenRoot keeps symlinks inside the
// directory from reaching the rest of the filesystem, so an override can only expose its own
// content. nil result means the directory is unusable and the embedded copy should be used.
func (s *Server) uiFS(name string) fs.FS {
	if s.WebappDir == "" {
		return nil
	}
	root, err := os.OpenRoot(filepath.Join(s.WebappDir, name))
	if err != nil {
		return nil
	}
	return root.FS()
}

// fallbackFS serves what primary has and falls back to secondary for the rest, so a partly
// populated override directory doesn't hide the assets it has no replacement for
type fallbackFS struct{ primary, secondary fs.FS }

func (f fallbackFS) Open(name string) (fs.File, error) {
	file, err := f.primary.Open(name)
	if err != nil {
		return f.secondary.Open(name)
	}
	return file, nil
}

// templateFuncs are the functions the page templates call
var templateFuncs = template.FuncMap{
	"list": func(args ...string) []string { return args },
	"inc":  func(i int) int { return i + 1 },
	"base": path.Base,
}

// parseTemplatesFS parses the page templates, each file from override when it has one and
// from embedded otherwise, so a template override lacks, such as a page added after it was
// copied, comes from the binary. The pages are the embedded root files, so another root file
// in override, such as a saved copy of a page, is left out; partials come from both. Each file
// is parsed once: html/template keeps an earlier body when a later definition is empty, so
// parsing the override over the embedded set would undo an override that empties a template.
func parseTemplatesFS(embedded, override fs.FS) (*template.Template, error) {
	pages, err := fs.Glob(embedded, "*.html")
	if err != nil {
		return nil, err
	}
	partials, err := fs.Glob(embedded, "partials/*.html")
	if err != nil {
		return nil, err
	}
	paths := map[string]fs.FS{}
	for _, name := range append(pages, partials...) {
		paths[name] = embedded
	}
	if override != nil {
		for _, name := range pages {
			if _, err := fs.Stat(override, name); err == nil {
				paths[name] = override
			}
		}
		ownPartials, err := fs.Glob(override, "partials/*.html")
		if err != nil {
			return nil, err
		}
		for _, name := range ownPartials {
			paths[name] = override
		}
	}
	// the layout first and the dashboard after it, as before, so a dashboard defined in
	// dashboard.html replaces a default the layout's block gives it; then the other pages
	// and the partials
	order := []string{"layout.html", "dashboard.html"}
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		if !slices.Contains(order, name) {
			order = append(order, name)
		}
	}
	tmpl := template.New("").Funcs(templateFuncs)
	for _, name := range order {
		if _, ok := paths[name]; !ok {
			continue
		}
		b, err := fs.ReadFile(paths[name], name)
		if err != nil {
			return nil, err
		}
		// named by base name, as ParseFS names them; parsed from the content, since a file
		// name is not a glob pattern
		if _, err := tmpl.New(path.Base(name)).Parse(string(b)); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
	}
	return tmpl, nil
}

// parseTemplates loads the embedded page templates with WebappDir's in place of the ones it
// has; if those do not parse, the embedded set is used alone
func (s *Server) parseTemplates() {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic(fmt.Sprintf("embedded templates unavailable: %s", err))
	}
	if fsys := s.uiFS("templates"); fsys != nil {
		dir := filepath.Join(s.WebappDir, "templates")
		tmpl, err := parseTemplatesFS(sub, fsys)
		if err == nil {
			log.Printf("[INFO] serving templates from %s", dir)
			s.templates = tmpl
			return
		}
		log.Printf("[WARN] can't parse templates from %s, using embedded, %s", dir, err)
	}
	s.templates = template.Must(parseTemplatesFS(sub, nil))
}

// staticAssets returns the filesystem with static assets, preferring files from WebappDir
// and using the embedded copy for whatever it doesn't provide
func (s *Server) staticAssets() fs.FS {
	// the subtree is embedded at build time, so a failure here is a packaging bug worth failing loudly on
	embedded, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(fmt.Sprintf("embedded static assets unavailable: %s", err))
	}
	if fsys := s.uiFS("static"); fsys != nil {
		log.Printf("[INFO] serving static assets from %s, embedded copies for missing files",
			filepath.Join(s.WebappDir, "static"))
		return fallbackFS{primary: fsys, secondary: embedded}
	}
	return embedded
}

// singleRange drops a Range header that asks for more than one range, so a static file is
// served whole instead of as a multipart answer of up to 200 parts, which net/http allows
// for a module on go 1.26 or later
func singleRange(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Range"), ",") { // net/http reads the first Range header only
			r = r.Clone(r.Context())
			r.Header.Del("Range")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() http.Handler {
	s.parseTemplates()

	r := routegroup.New(http.NewServeMux())

	// Common middleware
	r.Use(rest.Recoverer(log.Default()))
	r.Use(rest.RealIP)
	r.Use(rest.AppInfo("rlb-stats", "umputun", s.Version), rest.Ping)

	// UI routes group
	infoLogger := logger.New(logger.Log(log.Default()), logger.Prefix("[INFO]"))
	r.Route(func(rUI *routegroup.Bundle) {
		rUI.Use(infoLogger.Handler)
		rUI.Use(rest.Throttle(10))

		rUI.HandleFunc("GET /", s.dashboardPage)
		rUI.HandleFunc("GET /fragment/dashboard", s.dashboardFragment)
		staticSub := s.staticAssets()
		rUI.Handle("GET /favicon.ico", singleRange(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, staticSub, "favicon.ico")
		})))
		rUI.Handle("GET /static/", singleRange(http.StripPrefix("/static/", http.FileServerFS(staticSub))))
	})

	// the episode page reads request records when its figures are not cached, so it gets a
	// small budget of its own, apart from the dashboard's
	r.Route(func(rEp *routegroup.Bundle) {
		rEp.Use(infoLogger.Handler)
		rEp.Use(rest.Throttle(2))
		rEp.HandleFunc("GET /episode", s.episodePage)
	})

	// API routes group
	debugLogger := logger.New(logger.Log(log.Default()), logger.Prefix("[DEBUG]"))
	r.Route(func(rAPI *routegroup.Bundle) {
		rAPI.Use(debugLogger.Handler)

		rAPI.Mount("/api").Route(func(r *routegroup.Bundle) {
			r.With(rest.Throttle(10)).HandleFunc("GET /candle", s.getCandle)
			r.With(rest.Throttle(2)).HandleFunc("GET /records", s.getRecords)
			r.With(rest.Throttle(100)).HandleFunc("POST /insert", s.insert)
		})
	})

	return r
}

// dashboardPage renders the full dashboard HTML page (GET /)
func (s *Server) dashboardPage(w http.ResponseWriter, r *http.Request) {
	s.renderDashboard(w, r, "layout.html")
}

// dashboardFragment renders only the dashboard content for HTMX swap (GET /fragment/dashboard)
func (s *Server) dashboardFragment(w http.ResponseWriter, r *http.Request) {
	s.renderDashboard(w, r, "dashboard")
}

// renderDashboard builds dashboard data and renders it with the given template,
// mapping bad-request errors to 400 and everything else to 500
func (s *Server) renderDashboard(w http.ResponseWriter, r *http.Request, tmpl string) {
	data, err := s.buildDashboardData(r)
	if err != nil {
		if bre, ok := errors.AsType[*badRequestError](err); ok {
			http.Error(w, bre.msg, http.StatusBadRequest)
		} else {
			log.Printf("[WARN] dashboard error, %s", err)
			http.Error(w, "failed to load dashboard data", http.StatusInternalServerError)
		}
		return
	}
	// render into a buffer first so a template error yields a clean 500 instead of a
	// 200 with a half-written body
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, tmpl, data); err != nil {
		log.Printf("[WARN] failed to render dashboard %s, %s", tmpl, err)
		http.Error(w, "failed to render dashboard", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// buildDashboardData assembles DashboardData from candles for the requested period
func (s *Server) buildDashboardData(r *http.Request) (*DashboardData, error) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = period24h
	}
	dur, ok := validPeriods[period]
	if !ok {
		return nil, &badRequestError{msg: fmt.Sprintf("invalid period %q", period)}
	}

	// horizon is how many hours of each episode the velocity chart shows
	horizon := r.URL.Query().Get("horizon")
	if horizon == "" {
		horizon = defaultHorizon
	}
	if _, ok := validHorizons[horizon]; !ok {
		return nil, &badRequestError{msg: fmt.Sprintf("invalid horizon %q", horizon)}
	}

	// node narrows summaries, chart and heatmap to one node; empty means all of them
	node := r.URL.Query().Get("node")
	if node == store.AllNode {
		node = ""
	}
	view := store.AllNode
	if node != "" {
		view = node
	}

	ctx := r.Context()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	loc := s.zone()

	// oldest timestamp in the store, used for the all-time summary and the "all" chart period
	oldest, _, err := s.Engine.TimeRange(ctx)
	if err != nil {
		return nil, fmt.Errorf("can't get time range: %w", err)
	}
	if oldest.IsZero() {
		oldest = now
	}

	// load the full history once; the chart window and every summary are derived from it in memory
	allCandles, err := s.Engine.Load(ctx, oldest, now)
	if err != nil {
		return nil, fmt.Errorf("can't load candles: %w", err)
	}

	// chart time range: whole history for "all", otherwise a trailing window.
	// allCandles is sorted ascending by StartMinute, so trailing windows are subslices, not copies
	chartFrom := now.Add(-dur)
	if period == periodAll {
		chartFrom = oldest
	}
	chartCandles := allCandles[firstIndexSince(allCandles, chartFrom):]

	// the node selector and the per-node table appear only when there is more than one node
	// to choose from; with a single node the aggregate is that node
	var nodeNames []string
	if all := computeNodeStats(allCandles); len(all) > 1 {
		nodeNames = make([]string, len(all))
		for i, n := range all {
			nodeNames[i] = n.Name
		}
	}
	if node != "" && !slices.Contains(nodeNames, node) {
		return nil, &badRequestError{msg: fmt.Sprintf("unknown node %q", node)}
	}

	// summary cards for fixed trailing windows plus all-time, all derived from allCandles
	specs := []struct {
		label string
		dur   time.Duration
		isAll bool
	}{
		{label: "1 hour", dur: time.Hour},
		{label: "24 hours", dur: 24 * time.Hour},
		{label: "1 week", dur: 7 * 24 * time.Hour},
		{label: "1 month", dur: 30 * 24 * time.Hour},
		{label: "All time", isAll: true},
	}

	summaries := make([]SummaryData, 0, len(specs))
	for _, sp := range specs {
		candles := allCandles
		if !sp.isAll {
			candles = allCandles[firstIndexSince(allCandles, now.Add(-sp.dur)):]
		}
		count, bytesSum := computeSummary(candles, view)
		summaries = append(summaries, SummaryData{
			Label:      sp.label,
			Count:      count,
			Bytes:      bytesSum,
			HumanBytes: humanBytes(bytesSum),
		})
	}

	// histogram buckets on round clock and calendar boundaries in the dashboard's zone
	step := chartStep(now.Sub(chartFrom))

	// the oldest bucket starts on the boundary before chartFrom and the newest runs past now;
	// both count only the part inside the period and are marked partial. "all" has no
	// earlier data to leave out, so its oldest bucket is whole
	partialFrom := chartFrom
	if period == periodAll {
		partialFrom = time.Time{}
	}
	var releases []feed.Episode
	if s.Releases != nil {
		releases = s.Releases.Releases(chartFrom, now)
	}
	chartJSON, chartRows := buildChartData(ctx, chartCandles, step, view, partialFrom, now, loc, releases)
	velocity := buildVelocityData(computeVelocity(allCandles, now, velocityEpisodes), horizon, loc)
	var stream StreamData
	if s.Sessions != nil {
		if stream, err = computeStream(ctx, s.Sessions, now, s.RecordsKeep, loc); err != nil {
			log.Printf("[WARN] can't read live stream sessions: %v", err)
		}
	}
	data := &DashboardData{
		Summaries:   summaries,
		ChartJSON:   chartJSON,
		ChartRows:   chartRows,
		Velocity:    velocity,
		Stream:      stream,
		HeatmapJSON: buildHeatmapData(computeHeatmap(chartCandles, view, loc)),
		Period:      period,
		TimeZone:    loc.String(),
		Node:        node,
		NodeNames:   nodeNames,
	}
	if len(nodeNames) > 1 {
		data.Nodes = computeNodeStats(chartCandles)
	}
	// files, countries, cities and apps are stored for the aggregate only, so a per-node view leaves them out
	if node == "" {
		data.Files = computeTopFiles(chartCandles, 20)
		countries := computeTopCountries(chartCandles, 0)
		data.Countries = countries[:min(20, len(countries))]
		var points []cityPoint
		if s.Places != nil {
			total, _ := computeSummary(chartCandles, store.AllNode)
			// the total counts whole minutes from chartFrom's next one, so the records start there too
			citiesFrom := chartFrom.Truncate(time.Minute)
			if citiesFrom.Before(chartFrom) {
				citiesFrom = citiesFrom.Add(time.Minute)
			}
			if data.Cities = s.topCities(ctx, period, dur, citiesFrom, now, total); data.Cities != nil {
				points = data.Cities.points
			}
		}
		data.CountryMap = buildCountryMap(countries, s.mapCodes(), points)
		data.Apps = computeTopApps(chartCandles, 20)
		data.GeoCredit = s.GeoCredit
	}
	return data, nil
}

// zone returns the time zone the pages show times in
func (s *Server) zone() *time.Location {
	if s.Location == nil {
		return time.UTC
	}
	return s.Location
}

// GET /api/candle?from=2022-04-06T05:06:17.041Z&to=2022-04-06T06:06:17.041Z&max_points=100&files=10
func (s *Server) getCandle(w http.ResponseWriter, r *http.Request) {
	from := r.URL.Query().Get("from")
	if from == "" {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("no 'from' field passed"), "no 'from' field passed")
		return
	}
	fromTime, err := time.Parse(time.RFC3339, from)
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't parse 'from' field")
		return
	}
	toTime := time.Now()
	if to := r.URL.Query().Get("to"); to != "" {
		t, terr := time.Parse(time.RFC3339, to)
		if terr != nil {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, terr, "can't parse 'to' field")
			return
		}
		toTime = t
	}
	// determine the aggregation interval: an explicit aggregate overrides max_points
	// (per the API docs), so when aggregate is present max_points is ignored entirely
	aggDuration := toTime.Sub(fromTime).Truncate(time.Second) / 100
	switch aggParam, maxPoints := r.URL.Query().Get("aggregate"), r.URL.Query().Get("max_points"); {
	case aggParam != "":
		aggDuration, err = time.ParseDuration(aggParam)
		if err != nil {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't parse 'aggregate' field")
			return
		}
		// aggregateCandles floors anything below a minute, so a non-positive value would answer 200
		// with an interval the caller never asked for
		if aggDuration <= 0 {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest,
				errors.New("aggregate must be positive"), "invalid 'aggregate' field")
			return
		}
	case maxPoints != "":
		i, perr := strconv.ParseInt(maxPoints, 10, 64)
		if perr != nil {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, perr, "can't parse 'max_points' field")
			return
		}
		if i <= 0 {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest,
				errors.New("max_points must be positive"), "invalid 'max_points' field")
			return
		}
		aggDuration = toTime.Sub(fromTime).Truncate(time.Second) / time.Duration(i)
	}

	candles, err := loadCandles(r.Context(), s.Engine, fromTime, toTime, aggDuration)
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't load candles")
		return
	}
	if files := r.URL.Query().Get("files"); files != "" {
		filesN, err := strconv.Atoi(files)
		if err != nil {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't parse 'files' field")
			return
		}
		candles = limitCandleFiles(candles, filesN)
	}

	rest.RenderJSON(w, candles)
}

// POST /api/insert
func (s *Server) insert(w http.ResponseWriter, r *http.Request) {
	decoder := json.NewDecoder(r.Body)
	var l store.LogRecord
	err := decoder.Decode(&l)
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "Problem decoding JSON")
		return
	}
	if l.Date.IsZero() {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("missing field in JSON"), "missing field in JSON: ts")
		return
	}
	if !store.OffsetInRange(l.Date) {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("time zone offset out of range"),
			"time zone offset out of range in ts")
		return
	}
	if l.DestHost == "" {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("missing field in JSON"), "missing field in JSON: dest")
		return
	}
	// store.AllNode is the synthetic node the aggregator writes every record into; accepting it as a
	// real dest would double-count into that bucket and corrupt the aggregate stats, so it is reserved
	if l.DestHost == store.AllNode {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("reserved dest"),
			fmt.Sprintf("dest '%s' is reserved", store.AllNode))
		return
	}
	if l.FileName == "" {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("missing field in JSON"), "missing field in JSON: file_name")
		return
	}
	if l.FromIP == "" {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("missing field in JSON"), "missing field in JSON: from_ip")
		return
	}
	err = saveLogRecord(s.Engine, s.Aggregator, l)
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusInternalServerError, err, "Problem saving LogRecord")
		return
	}

	rest.RenderJSON(w, rest.JSON{"result": "ok"})
}
