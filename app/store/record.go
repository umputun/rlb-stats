package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	recordsBucket = []byte("requests") // Record per counted-or-not request, keyed by end time
	metaBucket    = []byte("meta")     // small settings the store keeps for itself
	listenerKeyID = []byte("listener-key")

	maxRecordTime = time.Unix(0, math.MaxInt64) // later than any record's end, the last time a record key can hold
)

// Record is one request that passed the input filters, as nginx logged it. Requests below
// the byte threshold are recorded too, so the counting rule can be applied again later. The
// client is kept only as a keyed hash of its IP and user agent.
type Record struct {
	End      time.Time   `json:"t"`            // when nginx finished the request
	Duration int64       `json:"d,omitempty"`  // request time in milliseconds, when logged
	Timed    bool        `json:"dt,omitempty"` // Duration is known
	File     string      `json:"f"`
	Host     string      `json:"h,omitempty"`
	Status   int         `json:"s"`
	Bytes    int64       `json:"b"`
	Range    string      `json:"r,omitempty"`
	Listener string      `json:"l"`            // keyed hash of client IP and user agent
	App      string      `json:"a,omitempty"`  // player, bot, library or browser name
	Kind     string      `json:"k,omitempty"`  // app, bot, library or browser
	Device   string      `json:"dv,omitempty"` // device category: mobile, computer, smart_speaker, ...
	Country  string      `json:"c,omitempty"`
	City     string      `json:"ci,omitempty"`
	LatLon   *[2]float64 `json:"ll,omitempty"` // the city's latitude and longitude, to two decimal places
	Counted  bool        `json:"n,omitempty"`  // this request completed a counted download
	// Stream marks a listening session of the live stream: not a download, and Duration is how
	// long the listener stayed connected
	Stream bool `json:"ls,omitempty"`
	// WindowAge is how many milliseconds after its listener's counting window for the file
	// opened this request ended, so a restart can rebuild the window from where it really started
	WindowAge int64 `json:"wa,omitempty"`
}

// Batch is what one save writes in a single transaction: minute candles, the request records
// behind them, and with a non-empty LogPath how far that log has been read
type Batch struct {
	Candles []Candle
	Records []Record
	LogPath string
	Pos     TailPosition
}

// SaveBatch stores a batch in one transaction, so a backlog of minutes costs one disk sync
// and the candles, records and read position never disagree after a crash. Candles are
// merged as Save does. An error before the commit stores nothing; an error from the commit's
// final sync may leave everything stored, so a caller must not save the same batch again.
func (s *Bolt) SaveBatch(b Batch) error {
	if len(b.Candles) == 0 && len(b.Records) == 0 && b.LogPath == "" {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		cb := tx.Bucket(bucket)
		for _, candle := range b.Candles {
			if err := putCandle(cb, candle); err != nil {
				return err
			}
		}
		rb := tx.Bucket(recordsBucket)
		// records arrive in time order, which is key order, so pages can be filled up instead of
		// split half empty, which bolt's default assumes for random inserts
		rb.FillPercent = 0.95
		for _, r := range b.Records {
			seq, err := rb.NextSequence()
			if err != nil {
				return err
			}
			v, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := rb.Put(recordKey(r.End, seq), v); err != nil {
				return err
			}
		}
		if b.LogPath == "" {
			return nil
		}
		b.Pos.SavedAt = time.Now()
		jpos, err := json.Marshal(b.Pos)
		if err != nil {
			return err
		}
		return tx.Bucket(tailBucket).Put([]byte(b.LogPath), jpos)
	})
}

// recordKey orders records by end time; the sequence keeps records ending in the same
// nanosecond apart
func recordKey(end time.Time, seq uint64) []byte {
	k := make([]byte, 16)
	binary.BigEndian.PutUint64(k, uint64(end.UnixNano())) //nolint:gosec // times before 1970 are not logged
	binary.BigEndian.PutUint64(k[8:], seq)
	return k
}

// Records calls fn for each record that ended in [from, to), oldest first, and stops at the
// first error fn returns. A record that cannot be read is skipped.
func (s *Bolt) Records(ctx context.Context, from, to time.Time, fn func(Record) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		end := recordKey(to, 0)
		for k, v := c.Seek(recordKey(from, 0)); k != nil && string(k) < string(end); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				continue
			}
			if err := fn(r); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordsPage returns up to limit records that ended in [from, to), oldest first, and the cursor
// of the last one returned when more may follow, nil when none do. A non-nil after continues
// from the record after that cursor. A record that cannot be read is skipped.
func (s *Bolt) RecordsPage(ctx context.Context, from, to time.Time, after []byte, limit int) ([]Record, []byte, error) {
	if limit <= 0 {
		return nil, nil, fmt.Errorf("limit %d is not positive", limit)
	}
	// a key holds nanoseconds up to maxRecordTime, and a later time would wrap round to an
	// earlier key
	to = minTime(to, maxRecordTime)
	if !from.Before(to) {
		return nil, nil, nil
	}
	var res []Record
	var last, next []byte // key of the last record returned, and the cursor when more follow
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		start, end := recordKey(from, 0), recordKey(to, 0)
		k, v := c.Seek(start)
		if after != nil && bytes.Compare(after, start) >= 0 {
			if k, v = c.Seek(after); k != nil && bytes.Equal(k, after) {
				k, v = c.Next()
			}
		}
		for ; k != nil && bytes.Compare(k, end) < 0; k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(res) == limit {
				next = last
				return nil
			}
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				continue
			}
			res, last = append(res, r), bytes.Clone(k)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return res, next, nil
}

// streamMarker is how an encoded Record marks a stream session, and countedMarker one that
// completed a counted download, so the queries below can skip the other records without
// decoding them
var (
	streamMarker  = []byte(`"ls":true`)
	countedMarker = []byte(`"n":true`)
)

// matching calls fn for each record that ended in [from, to) and whose encoding contains
// marker, oldest first, decoding only those, and stops at the first error fn returns
func (s *Bolt) matching(ctx context.Context, from, to time.Time, marker []byte, fn func(Record) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		end := recordKey(to, 0)
		for k, v := c.Seek(recordKey(from, 0)); k != nil && string(k) < string(end); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !bytes.Contains(v, marker) {
				continue
			}
			var r Record
			if err := json.Unmarshal(v, &r); err != nil {
				continue
			}
			if err := fn(r); err != nil {
				return err
			}
		}
		return nil
	})
}

// Sessions calls fn for each live stream session that ended in [from, to), oldest first. It
// reads the same records as Records, decoding only the sessions, which are a small share of them.
func (s *Bolt) Sessions(ctx context.Context, from, to time.Time, fn func(Record) error) error {
	return s.matching(ctx, from, to, streamMarker, func(r Record) error {
		if !r.Stream {
			return nil
		}
		return fn(r)
	})
}

// listenerField opens the listener hash in an encoded Record; a string value cannot hold it
// unescaped, so its first match is the field itself
var listenerField = []byte(`"l":"`)

// CountedListeners calls fn with the listener and end time of each record that ended before
// to and completed a counted download, oldest first. It reads the end time from the key and
// the listener from the encoded record, without decoding it, so it can pass over a year of
// records in about a second. The listener bytes are valid only during the call.
func (s *Bolt) CountedListeners(ctx context.Context, to time.Time, fn func(listener []byte, end time.Time) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		last := recordKey(to, 0)
		for k, v := c.First(); k != nil && string(k) < string(last); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !bytes.Contains(v, countedMarker) {
				continue
			}
			i := bytes.Index(v, listenerField)
			if i < 0 {
				continue
			}
			rest := v[i+len(listenerField):]
			j := bytes.IndexByte(rest, '"')
			if j < 0 || len(k) < 8 {
				continue
			}
			end := time.Unix(0, int64(binary.BigEndian.Uint64(k[:8]))) //nolint:gosec // keys hold non-negative nanoseconds
			if err := fn(rest[:j], end); err != nil {
				return err
			}
		}
		return nil
	})
}

// FileDownloads calls fn for each record that completed a counted download of a file named
// name, under any path and on any host, oldest first. Only the records whose encoding holds
// the name are decoded.
func (s *Bolt) FileDownloads(ctx context.Context, name string, fn func(Record) error) error {
	quoted, err := json.Marshal(name)
	if err != nil {
		return fmt.Errorf("encode file name %q: %w", name, err)
	}
	marker := quoted[1 : len(quoted)-1] // the name as the encoded record spells it
	return s.matching(ctx, time.Unix(0, 0), maxRecordTime, marker, func(r Record) error {
		if !r.Counted || path.Base(r.File) != name {
			return nil
		}
		return fn(r)
	})
}

// Place is where a counted download came from, as its request record holds it
type Place struct {
	Country string
	City    string
	LatLon  *[2]float64 // latitude and longitude, nil for a record stored without them
}

// countryField, cityField and latLonField open those fields in an encoded Record. Each starts
// with a quote that a string value cannot hold unescaped, so its first match is the field.
var (
	countryField = []byte(`"c":`)
	cityField    = []byte(`"ci":`)
	latLonField  = []byte(`"ll":`)
)

// CountedPlaces calls fn with the place of each record that ended in [from, to), completed a
// counted download and has a city, oldest first. It decodes only the three fields of the
// place, which makes a pass over a year of records several times faster than decoding them.
func (s *Bolt) CountedPlaces(ctx context.Context, from, to time.Time, fn func(Place) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		end := recordKey(to, 0)
		for k, v := c.Seek(recordKey(from, 0)); k != nil && string(k) < string(end); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !bytes.Contains(v, countedMarker) {
				continue
			}
			var p Place
			if !decodeField(v, cityField, &p.City) || p.City == "" || !decodeField(v, countryField, &p.Country) {
				continue
			}
			var ll [2]float64
			if decodeField(v, latLonField, &ll) {
				p.LatLon = &ll
			}
			if err := fn(p); err != nil {
				return err
			}
		}
		return nil
	})
}

// decodeField decodes the value of the field that name opens in the encoded record v into
// dst, a string or an array of numbers. It reports false when v has no such field or its
// value does not decode.
func decodeField(v, name []byte, dst any) bool {
	_, after, ok := bytes.Cut(v, name)
	if !ok {
		return false
	}
	rest := after
	n := jsonValueEnd(rest)
	if n < 0 {
		return false
	}
	raw := rest[:n]
	if sp, ok := dst.(*string); ok && bytes.IndexByte(raw, '\\') < 0 {
		*sp = string(raw[1 : len(raw)-1]) // nothing escaped: the bytes between the quotes
		return true
	}
	return json.Unmarshal(raw, dst) == nil
}

// jsonValueEnd returns the length of the string or array of numbers v starts with, or -1
func jsonValueEnd(v []byte) int {
	switch {
	case len(v) > 0 && v[0] == '"':
		for i := 1; i < len(v); i++ {
			switch v[i] {
			case '\\':
				i++ // the escaped character
			case '"':
				return i + 1
			}
		}
	case len(v) > 0 && v[0] == '[':
		if j := bytes.IndexByte(v, ']'); j > 0 {
			return j + 1
		}
	}
	return -1
}

// PruneRecords deletes the records that ended before cutoff and returns how many. Candles
// are kept: the counts of that period stay, only recounting and crossed queries go.
func (s *Bolt) PruneRecords(cutoff time.Time) (int, error) {
	if cutoff.Before(time.Unix(0, 0)) {
		return 0, nil // keys are unsigned nanoseconds since 1970; no record is older
	}
	deleted := 0
	end := recordKey(cutoff, 0)
	for {
		// delete in chunks so a large backlog does not hold one long write transaction
		n := 0
		err := s.db.Update(func(tx *bolt.Tx) error {
			c := tx.Bucket(recordsBucket).Cursor()
			for k, _ := c.First(); k != nil && string(k) < string(end) && n < 10000; k, _ = c.Next() {
				if err := c.Delete(); err != nil {
					return err
				}
				n++
			}
			return nil
		})
		deleted += n
		if err != nil || n < 10000 {
			return deleted, err
		}
	}
}

// ListenerKey returns the key that hashes client IPs and user agents into listener ids. It
// is generated on first use and kept in the store, so ids stay stable across restarts while
// the IPs themselves are never stored.
func (s *Bolt) ListenerKey() ([]byte, error) {
	var key []byte
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(metaBucket)
		if v := b.Get(listenerKeyID); len(v) > 0 {
			key = append([]byte(nil), v...)
			return nil
		}
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return fmt.Errorf("generate listener key: %w", err)
		}
		return b.Put(listenerKeyID, key)
	})
	return key, err
}

// LastRecordEnd returns the end time of the newest record, and false when there is none
func (s *Bolt) LastRecordEnd() (time.Time, bool, error) {
	var end time.Time
	var ok bool
	err := s.db.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(recordsBucket).Cursor().Last()
		if len(k) < 8 {
			return nil
		}
		end, ok = time.Unix(0, int64(binary.BigEndian.Uint64(k[:8]))), true //nolint:gosec // written from UnixNano
		return nil
	})
	return end, ok, err
}

// minTime returns the earlier of a and b
func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
