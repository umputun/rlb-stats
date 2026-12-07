package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	recordsBucket = []byte("requests") // Record per counted-or-not request, keyed by end time
	metaBucket    = []byte("meta")     // small settings the store keeps for itself
	listenerKeyID = []byte("listener-key")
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

// streamMarker is how an encoded Record marks a stream session, so Sessions can skip the
// other records without decoding them
var streamMarker = []byte(`"ls":true`)

// Sessions calls fn for each live stream session that ended in [from, to), oldest first. It
// reads the same records as Records, decoding only the sessions, which are a small share of them.
func (s *Bolt) Sessions(ctx context.Context, from, to time.Time, fn func(Record) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(recordsBucket).Cursor()
		end := recordKey(to, 0)
		for k, v := c.Seek(recordKey(from, 0)); k != nil && string(k) < string(end); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !bytes.Contains(v, streamMarker) {
				continue
			}
			var r Record
			if err := json.Unmarshal(v, &r); err != nil || !r.Stream {
				continue
			}
			if err := fn(r); err != nil {
				return err
			}
		}
		return nil
	})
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
