package store

import (
	"time"
)

// AllNode is the synthetic node name aggregating stats across every destination node
const AllNode = "all"

// Candle contain one minute candle from log entries for that period
type Candle struct {
	Nodes       map[string]Info
	StartMinute time.Time
}

// Info contain single node download statistics
type Info struct {
	Volume    int
	Files     map[string]int
	Bytes     int64
	Countries map[string]int
}

// NewInfo create empty node information
func NewInfo() Info {
	return Info{
		Volume:    0,
		Files:     map[string]int{},
		Bytes:     0,
		Countries: map[string]int{},
	}
}

// LogRecord contains meaningful subset of data from nginx (or rlb) access log
type LogRecord struct {
	FromIP   string    `json:"from_ip"`
	FileName string    `json:"file_name"`
	DestHost string    `json:"dest"`
	Date     time.Time `json:"ts"`
	Bytes    int64     `json:"bytes,omitempty"`
	Country  string    `json:"country,omitempty"`

	// Decided marks a record whose counting is already settled by the nginx counter: Counted
	// says whether it is a download. The aggregator then adds it as it is, without its own
	// per-minute de-duplication by file and IP, which applies to RLB inserts.
	Decided bool `json:"-"`
	Counted bool `json:"-"`
}

// OffsetInRange reports whether t's time zone offset is under a day. Parsing, JSON decoding
// included, accepts offsets up to ±24:60, but a candle holding a time whose offset is a day or
// more cannot be encoded to JSON, and a save that fails on it loses every candle saved with it.
func OffsetInRange(t time.Time) bool {
	_, offset := t.Zone()
	return offset > -24*3600 && offset < 24*3600
}

// NewCandle create empty candle
func NewCandle() (c Candle) {
	c.Nodes = map[string]Info{}
	c.StartMinute = time.Time{}
	return c
}

// mergeCandles combines the per-node volumes, file counts, bytes and country counts of
// base and add into a single candle, keeping add's StartMinute. used to accumulate
// multiple writes for the same minute instead of overwriting one with another.
//
// this runs only on the abnormal path where a minute is saved twice (flush-on-shutdown
// then restart, or a minute split across concurrent inserts); normal operation saves
// each minute once and never merges. counts are summed, so an ip+file pair that appears
// in both fragments is counted more than once - accepted as a best-effort recovery,
// since the alternative (overwrite) drops the earlier fragment entirely. exact
// cross-fragment de-duplication would require persisting the dedup keys.
func mergeCandles(base, add Candle) Candle {
	merged := NewCandle()
	merged.StartMinute = add.StartMinute
	for _, src := range []Candle{base, add} {
		for name, info := range src.Nodes {
			node, ok := merged.Nodes[name]
			if !ok {
				node = NewInfo()
			}
			node.Volume += info.Volume
			node.Bytes += info.Bytes
			for file, count := range info.Files {
				node.Files[file] += count
			}
			for country, count := range info.Countries {
				node.Countries[country] += count
			}
			merged.Nodes[name] = node
		}
	}
	return merged
}

// Update log destination node and add same stats to AllNode. counts Volume once per call;
// Bytes land on both the destination node and AllNode. Countries are tracked on AllNode only
// (per-host country breakdown is not surfaced).
func (c *Candle) Update(l LogRecord) {
	for _, nodeName := range []string{l.DestHost, AllNode} {
		node, ok := c.Nodes[nodeName]
		if !ok {
			node = NewInfo()
		}
		if nodeName == AllNode { // files and countries kept in AllNode only
			node.Files[l.FileName]++
			if l.Country != "" {
				node.Countries[l.Country]++
			}
		}
		node.Volume++
		node.Bytes += l.Bytes
		c.Nodes[nodeName] = node
	}
	c.StartMinute = l.Date
}

// AddBytes adds Bytes from a deduplicated entry (same file+ip within the minute) without
// bumping Volume, Files or Countries. a single listener's range-request burst is one
// download but the bandwidth is the full sum of every response body.
func (c *Candle) AddBytes(l LogRecord) {
	if l.Bytes == 0 {
		return
	}
	for _, nodeName := range []string{l.DestHost, AllNode} {
		node, ok := c.Nodes[nodeName]
		if !ok {
			node = NewInfo()
		}
		node.Bytes += l.Bytes
		c.Nodes[nodeName] = node
	}
}
