package store

import (
	"context"
	"time"
)

// Engine defines interface to save log entries and load candles
type Engine interface {
	Save(candle Candle) (err error)
	Load(ctx context.Context, periodStart, periodEnd time.Time) (result []Candle, err error)
	TimeRange(ctx context.Context) (oldest, newest time.Time, err error)
}

// TailPosition is how far a tailed log has been read into stored candles: the inode of the
// file and the byte offset in it of the first line not yet counted. Head identifies the
// file's content by a hash of its first line, so a file truncated and rewritten in place,
// which keeps its inode, is not mistaken for the one the offset belongs to, and a rotated
// copy of it is found. SavedAt is when the position was stored; it orders rotated files only
// when the file Head names is gone.
type TailPosition struct {
	Inode   uint64    `json:"inode"`
	Offset  int64     `json:"offset"`
	Head    string    `json:"head,omitempty"`
	SavedAt time.Time `json:"saved_at"`
}
