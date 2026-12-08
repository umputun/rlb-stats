package web

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	log "github.com/go-pkgz/lgr"
	"github.com/go-pkgz/rest"

	"github.com/umputun/rlb-stats/app/store"
)

// RecordPager reads the stored request records a page at a time, as store.Bolt does
type RecordPager interface {
	RecordsPage(ctx context.Context, from, to time.Time, after []byte, limit int) ([]store.Record, []byte, error)
}

const (
	defaultRecordsLimit = 1000  // records in a page when the request names no limit
	maxRecordsLimit     = 10000 // most records in a page
)

// RecordsPage is the answer of GET /api/records
type RecordsPage struct {
	Records []APIRecord `json:"records"`
	Next    string      `json:"next,omitempty"` // cursor of the next page; empty on the last one
}

// APIRecord is one stored request, as the records API returns it
type APIRecord struct {
	Time       time.Time `json:"time"`                  // when nginx finished the request
	DurationMs *int64    `json:"duration_ms,omitempty"` // request time, when logged
	File       string    `json:"file"`
	Host       string    `json:"host,omitempty"`
	Status     int       `json:"status"`
	Bytes      int64     `json:"bytes"`
	Range      string    `json:"range,omitempty"`
	Listener   string    `json:"listener"` // keyed hash of the client IP and user agent
	App        string    `json:"app,omitempty"`
	Kind       string    `json:"kind,omitempty"` // app, bot, library or browser
	Device     string    `json:"device,omitempty"`
	Country    string    `json:"country,omitempty"`
	City       string    `json:"city,omitempty"`
	Lat        *float64  `json:"lat,omitempty"`
	Lon        *float64  `json:"lon,omitempty"`
	Counted    bool      `json:"counted"` // completed a counted download
	Stream     bool      `json:"stream"`  // a listening session of the live stream
	// how long after its listener's counting window for the file opened the request ended,
	// to apply the counting rule again from the records
	WindowAgeMs int64 `json:"window_age_ms,omitempty"`
}

func apiRecord(r store.Record) APIRecord {
	res := APIRecord{Time: r.End.UTC(), File: r.File, Host: r.Host, Status: r.Status, Bytes: r.Bytes, Range: r.Range,
		Listener: r.Listener, App: r.App, Kind: r.Kind, Device: r.Device, Country: r.Country, City: r.City,
		Counted: r.Counted, Stream: r.Stream, WindowAgeMs: r.WindowAge}
	if r.Timed {
		d := r.Duration
		res.DurationMs = &d
	}
	if r.LatLon != nil {
		lat, lon := r.LatLon[0], r.LatLon[1]
		res.Lat, res.Lon = &lat, &lon
	}
	return res
}

// GET /api/records?from=<RFC3339>&to=<RFC3339>&limit=<n>&next=<cursor> lists the stored request
// records that ended in [from, to), oldest first, a page at a time
func (s *Server) getRecords(w http.ResponseWriter, r *http.Request) {
	if s.RecordPages == nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusNotFound, errors.New("no request records"),
			"request records are kept in nginx tail mode only")
		return
	}
	q := r.URL.Query()
	from, err := time.Parse(time.RFC3339, q.Get("from"))
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't parse 'from' field")
		return
	}
	to := time.Now()
	if s.now != nil {
		to = s.now()
	}
	if v := q.Get("to"); v != "" {
		if to, err = time.Parse(time.RFC3339, v); err != nil {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, err, "can't parse 'to' field")
			return
		}
	}
	if from.Before(time.Unix(0, 0)) || !to.After(from) {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, errors.New("bad range"),
			"'from' must be after 1970 and before 'to'")
		return
	}
	limit := defaultRecordsLimit
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit <= 0 || limit > maxRecordsLimit {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, fmt.Errorf("limit %q", v),
				fmt.Sprintf("'limit' must be from 1 to %d", maxRecordsLimit))
			return
		}
	}
	var after []byte
	if v := q.Get("next"); v != "" {
		if after, err = hex.DecodeString(v); err != nil || len(after) != 16 {
			rest.SendErrorJSON(w, r, log.Default(), http.StatusBadRequest, fmt.Errorf("cursor %q", v), "can't parse 'next' field")
			return
		}
	}
	recs, next, err := s.RecordPages.RecordsPage(r.Context(), from, to, after, limit)
	if err != nil {
		rest.SendErrorJSON(w, r, log.Default(), http.StatusInternalServerError, err, "can't read records")
		return
	}
	page := RecordsPage{Records: make([]APIRecord, 0, len(recs))}
	for _, rec := range recs {
		page.Records = append(page.Records, apiRecord(rec))
	}
	if next != nil {
		page.Next = hex.EncodeToString(next)
	}
	rest.RenderJSON(w, page)
}
