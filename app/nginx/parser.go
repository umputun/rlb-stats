// Package nginx parses access-log lines emitted by nginx with a fixed log_format
// extended for use with rlb-stats, and feeds them through a tailer + filter pipeline
// into store.LogRecord values the Aggregator understands.
package nginx

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/umputun/rlb-stats/app/store"
)

// LogFormat is the nginx log_format directive Parse expects. Any deployment pointing
// rlb-stats at an access log should configure nginx with this exact format so every field
// lands where the regex looks for it. The $request_time after $http_range is optional for
// the parser: lines in the shorter LogFormatV1 still parse, with no duration.
const LogFormat = LogFormatV1 + ` $request_time`

// LogFormatV1 is the first version of the format, which ends at $http_range. Parse
// accepts it so a deployment configured from the earlier README keeps counting.
const LogFormatV1 = `$remote_addr - - [$time_local] "$request" $status $body_bytes_sent ` +
	`"$http_host" "$http_referer" "$http_user_agent" $scheme ` +
	`"$http_cf_connecting_ip" "$http_cf_ipcountry" "$http_range"`

// timeLayout matches nginx's $time_local, e.g. 26/Apr/2026:21:52:30 +0000
const timeLayout = "02/Jan/2006:15:04:05 -0700"

// lineRE matches LogFormat. The three CF fields of LogFormatV1 are required: a line
// without them fails parse so pre-update nginx output logs at DEBUG instead of being
// silently matched with empty CF values. The $request_time LogFormat adds is optional.
var lineRE = regexp.MustCompile(
	`^(?P<remote>\S+) \S+ \S+ \[(?P<time>[^\]]+)\] ` +
		`"(?P<request>[^"]*)" (?P<status>\d+) (?P<bytes>\d+) ` +
		`"(?P<host>[^"]*)" "(?P<referer>[^"]*)" "(?P<ua>[^"]*)" (?P<scheme>\S+) ` +
		`"(?P<cfip>[^"]*)" "(?P<cfcountry>[^"]*)" "(?P<range>[^"]*)"` +
		`(?: (?P<rtime>\S+))?\s*$`,
)

// Parsed holds the raw fields a single log line yields; it is what Filter inspects before
// the record is converted to store.LogRecord. Keeping method, status, host and path out
// of LogRecord lets Filter decide without constructing the heavier record.
type Parsed struct {
	Method    string
	Status    int
	Path      string
	Host      string
	ClientIP  string // $remote_addr, or CF-Connecting-IP once TrustCloudflare is applied
	Country   string // empty, or CF-IPCountry once TrustCloudflare is applied
	UserAgent string // $http_user_agent, empty when nginx logged "-"

	// Cloudflare's headers as logged. Any client that reaches nginx directly can send them,
	// so they are used only through TrustCloudflare, for a deployment behind Cloudflare.
	CFConnectingIP string // empty when nginx logged "-"
	CFCountry      string // normalised by resolveCountry
	Range          string // $http_range, empty when nginx logged "-"
	Bytes          int64
	Date           time.Time // $time_local: when nginx finished the request and wrote the line

	// $request_time: from the first byte read from the client to the log write. Timed is
	// false for LogFormatV1 lines and for a value that is not a duration.
	Timed    bool
	Duration time.Duration
}

// ErrBadLine indicates a line that does not match the required log_format. Callers log
// these at DEBUG; a nginx that still emits the pre-update format produces nothing but
// these until it is reconfigured.
var ErrBadLine = errors.New("line does not match expected log_format")

// Parse extracts the fields from one nginx log line. It returns ErrBadLine for any line
// that fails to match the full log_format, including old-format lines missing the three
// trailing CF fields.
func Parse(line string) (Parsed, error) {
	m := lineRE.FindStringSubmatch(line)
	if m == nil {
		return Parsed{}, fmt.Errorf("%w: %q", ErrBadLine, truncate(line, 200))
	}
	g := map[string]string{}
	for i, name := range lineRE.SubexpNames() {
		if name != "" {
			g[name] = m[i]
		}
	}

	t, err := time.Parse(timeLayout, g["time"])
	if err != nil {
		return Parsed{}, fmt.Errorf("parse time %q: %w", g["time"], err)
	}
	if !store.OffsetInRange(t) {
		return Parsed{}, fmt.Errorf("%w: time zone offset out of range in %q", ErrBadLine, g["time"])
	}

	status, err := strconv.Atoi(g["status"])
	if err != nil {
		return Parsed{}, fmt.Errorf("parse status %q: %w", g["status"], err)
	}

	bytesVal, err := strconv.ParseInt(g["bytes"], 10, 64)
	if err != nil {
		return Parsed{}, fmt.Errorf("parse body_bytes_sent %q: %w", g["bytes"], err)
	}

	method, path, ok := splitRequest(g["request"])
	if !ok {
		return Parsed{}, fmt.Errorf("%w: malformed request %q", ErrBadLine, g["request"])
	}

	p := Parsed{
		Method:         method,
		Status:         status,
		Path:           path,
		Host:           g["host"],
		ClientIP:       g["remote"],
		UserAgent:      unescape(dashEmpty(g["ua"])),
		CFConnectingIP: dashEmpty(g["cfip"]),
		CFCountry:      resolveCountry(g["cfcountry"]),
		Range:          dashEmpty(g["range"]),
		Bytes:          bytesVal,
		Date:           t,
	}
	if g["rtime"] != "" {
		parseDuration(&p, g["rtime"])
	}
	return p, nil
}

// parseDuration fills the duration from $request_time. A malformed value leaves it unknown
// instead of failing the line: the download still counts. nginx writes seconds with
// millisecond precision; anything negative, NaN or beyond a decade is not a request time.
func parseDuration(p *Parsed, rtime string) {
	if secs, err := strconv.ParseFloat(rtime, 64); err == nil && secs >= 0 && secs < 10*365*24*3600 {
		p.Timed = true
		p.Duration = time.Duration(secs * float64(time.Second)).Round(time.Millisecond)
	}
}

// dashEmpty maps nginx's "-" placeholder for an absent header to an empty string.
func dashEmpty(s string) string {
	if s == "-" {
		return ""
	}
	return s
}

// unescape reverses nginx's default access-log escaping, which writes the double quote,
// the backslash and every byte outside printable ASCII as \xHH, so a user agent quoting
// "x" arrives as \x22x\x22 and a UTF-8 name as Z\xC3\xBCrich. Sequences that are not a
// valid \xHH pair stay as they are, and the result is valid UTF-8.
func unescape(s string) string {
	if !strings.Contains(s, `\x`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return strings.ToValidUTF8(b.String(), "\uFFFD")
}

// ToRecord builds the store.LogRecord that lands in the aggregator. DestHost is the Host
// header so each nginx vhost (radio-t.com, cdn.radio-t.com, news.radio-t.com) becomes a
// distinct "node" in the dashboard, replacing the per-rlb-redirect-target split.
//
// A Host header matching the reserved AllNode value (literally "all") is mapped to a
// safe placeholder so Candle.Update does not iterate over ["all", "all"] and double-count
// the request. The reserved-dest check on POST /api/insert catches this on the HTTP
// path; here we remap silently because nginx cannot know about rlb-stats internals.
func (p Parsed) ToRecord() store.LogRecord {
	host := p.Host
	if host == store.AllNode {
		host = "all-host"
	}
	return store.LogRecord{
		FromIP:   p.ClientIP,
		FileName: p.Path,
		DestHost: host,
		Date:     p.Date,
		Bytes:    p.Bytes,
		Country:  p.Country,
	}
}

// splitRequest extracts method and path from "$request" (e.g. "GET /foo?x=1 HTTP/2.0").
// The query string is dropped — podcast stats key by file path and query-string noise
// (CDN cache busters, player analytics) would fragment the Files map.
func splitRequest(req string) (method, path string, ok bool) {
	parts := strings.SplitN(req, " ", 3)
	if len(parts) < 2 {
		return "", "", false
	}
	method = parts[0]
	path = parts[1]
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	return method, path, true
}

// TrustCloudflare returns p with the client IP and country Cloudflare sent: the IP from
// CF-Connecting-IP when it was logged, $remote_addr otherwise, and the country from
// CF-IPCountry. Behind Cloudflare $remote_addr is an edge server, so without this every
// client of one edge looks the same.
func (p Parsed) TrustCloudflare() Parsed {
	if p.CFConnectingIP != "" {
		p.ClientIP = p.CFConnectingIP
	}
	p.Country = p.CFCountry
	return p
}

// resolveCountry normalises Cloudflare's CF-IPCountry: "-", "XX" (unknown) and "T1"
// (Tor exit) collapse to empty so they do not pollute the top-countries panel.
func resolveCountry(c string) string {
	switch c {
	case "", "-", "XX", "T1":
		return ""
	}
	return c
}

// truncate shortens an error message when a very long log line fails to parse so the
// WARN/DEBUG log does not dump a megabyte of input.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
