package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	log "github.com/go-pkgz/lgr"
	bolt "go.etcd.io/bbolt"
)

var (
	bucket     = []byte("stats")
	tailBucket = []byte("tail") // TailPosition per log path
)

// Bolt implements store.Engine with boltdb
type Bolt struct {
	db *bolt.DB
}

// NewBolt makes persistent boltdb based store
func NewBolt(dbFile string) (*Bolt, error) {
	log.Printf("[INFO] bolt (persistent) store, %s", dbFile)
	db, err := bolt.Open(dbFile, 0600, &bolt.Options{Timeout: 1 * time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucket, tailBucket} {
			if _, e := tx.CreateBucketIfNotExists(name); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Bolt{db: db}, nil
}

// Close closes the underlying boltdb
func (s *Bolt) Close() error {
	return s.db.Close()
}

// Save Candles with starting minute time.Unix() as a key for bolt range query.
// keys are decimal Unix timestamps; lexicographic ordering matches numeric ordering
// because all timestamps since 1973 are 10 digits (remains true until 2286).
func (s *Bolt) Save(candle Candle) (err error) {
	return s.SaveMany([]Candle{candle}, "", TailPosition{})
}

// SaveMany stores candles in one transaction, so a backlog of minutes costs one disk sync
// instead of one per minute. Each candle is merged as Save does. With a non-empty logPath
// the same transaction records pos as how far that log has been counted, so the position
// and the counts never disagree after a crash. An error before the commit stores nothing;
// an error from the commit's final sync may leave everything stored, so a caller must not
// save the same candles again.
func (s *Bolt) SaveMany(candles []Candle, logPath string, pos TailPosition) error {
	if len(candles) == 0 && logPath == "" {
		return nil
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		for _, candle := range candles {
			if err := putCandle(b, candle); err != nil {
				return err
			}
		}
		if logPath == "" {
			return nil
		}
		pos.SavedAt = time.Now()
		jpos, err := json.Marshal(pos)
		if err != nil {
			return err
		}
		return tx.Bucket(tailBucket).Put([]byte(logPath), jpos)
	})
	if err != nil {
		return err
	}
	if len(candles) > 0 {
		log.Printf("[DEBUG] saved %d candle(s), last StartMinute=%v", len(candles), candles[len(candles)-1].StartMinute.Unix())
	}
	return nil
}

// TailPosition returns how far logPath has been counted, and false when it has no record
func (s *Bolt) TailPosition(logPath string) (pos TailPosition, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(tailBucket).Get([]byte(logPath))
		if v == nil {
			return nil
		}
		ok = true
		return json.Unmarshal(v, &pos)
	})
	return pos, ok, err
}

// putCandle writes one candle under its minute key, merging it with any candle already
// stored for that minute so a second write for the same StartMinute (flush-on-shutdown then
// restart, or a minute split across concurrent inserts) adds to it instead of overwriting
// and losing earlier stats.
func putCandle(b *bolt.Bucket, candle Candle) error {
	key := fmt.Appendf(nil, "%d", candle.StartMinute.Unix())
	if existing := b.Get(key); existing != nil {
		var prev Candle
		if e := json.Unmarshal(existing, &prev); e != nil {
			// existing entry is unreadable; overwrite it rather than failing the save
			// and losing the new candle too
			log.Printf("[WARN] can't unmarshal stored candle for key %s, overwriting: %s", key, e)
		} else {
			candle = mergeCandles(prev, candle)
		}
	}
	jdata, err := json.Marshal(candle)
	if err != nil {
		return err
	}
	return b.Put(key, jdata)
}

// TimeRange returns the oldest and newest candle timestamps in the store.
// returns zero times with no error if the bucket is empty.
func (s *Bolt) TimeRange(ctx context.Context) (oldest, newest time.Time, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		c := b.Cursor()

		firstKey, _ := c.First()
		if firstKey == nil {
			return nil // empty bucket
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var firstUnix int64
		if _, scanErr := fmt.Sscanf(string(firstKey), "%d", &firstUnix); scanErr != nil {
			return fmt.Errorf("parse oldest key %q: %w", firstKey, scanErr)
		}
		oldest = time.Unix(firstUnix, 0)

		lastKey, _ := c.Last()
		var lastUnix int64
		if _, scanErr := fmt.Sscanf(string(lastKey), "%d", &lastUnix); scanErr != nil {
			return fmt.Errorf("parse newest key %q: %w", lastKey, scanErr)
		}
		newest = time.Unix(lastUnix, 0)

		return nil
	})
	return oldest, newest, err
}

// Load Candles by period
func (s *Bolt) Load(ctx context.Context, periodStart, periodEnd time.Time) (result []Candle, err error) {
	result = []Candle{}
	err = s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		c := b.Cursor()

		minimum := fmt.Appendf(nil, "%d", periodStart.Unix())
		maximum := fmt.Appendf(nil, "%d", periodEnd.Unix())

		for k, v := c.Seek(minimum); k != nil && bytes.Compare(k, maximum) <= 0; k, v = c.Next() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			newCandle := Candle{}
			if e := json.Unmarshal(v, &newCandle); e != nil {
				// a single unreadable entry shouldn't fail the whole range read, the dashboard
				// scans the full history and would go blank because of one damaged candle
				log.Printf("[WARN] can't unmarshal stored candle for key %s, skipping: %s", k, e)
				continue
			}
			result = append(result, newCandle)
		}
		return nil
	})
	return result, err
}
