// Package feed reads podcast RSS feeds for the title and release time of each episode, matched
// to the file its enclosure names. The episodes are kept in memory and refreshed in the
// background, so pages never wait on a feed and work without one.
package feed

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/go-pkgz/lgr"
)

const (
	fetchTimeout    = time.Minute
	maxRedirects    = 10 // as many as http.Client follows by default
	refreshInterval = 30 * time.Minute
)

// maxFeedSize is the number of bytes read from one feed; a larger one fails to parse
var maxFeedSize int64 = 64 << 20

// Episode is a feed item with an enclosure
type Episode struct {
	File      string    // base name of the enclosure URL's path, decoded
	Title     string    // the item's title, possibly empty
	Published time.Time // the item's pubDate; zero when it is missing or does not parse
}

// Feed keeps the episodes of one or more feeds. Lookups never block on a fetch.
type Feed struct {
	URLs   []string
	Client *http.Client // its Transport and Timeout are used; nil means the default transport and a one-minute timeout

	mu       sync.RWMutex
	byURL    map[string][]Episode // the last good read of each feed
	byFile   map[string]Episode   // the earliest listed feed wins for a file in several
	released []Episode            // episodes with a release time, oldest first
}

// CleanURLs trims the feed URLs and drops empty ones, as an environment variable split on
// commas leaves the spaces after them, a carriage return or an empty value
func CleanURLs(urls []string) []string {
	var res []string
	for _, u := range urls {
		if u = strings.TrimSpace(u); u != "" {
			res = append(res, u)
		}
	}
	return res
}

// Run reads the feeds now and then every 30 minutes until ctx is cancelled. A feed that fails
// keeps the episodes of its last good read.
func (f *Feed) Run(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		f.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Refresh reads every feed once and replaces the episodes of those read successfully
func (f *Feed) Refresh(ctx context.Context) {
	fresh := map[string][]Episode{}
	for i, u := range f.URLs {
		eps, err := f.fetch(ctx, u)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("[WARN] can't read feed %d of %d (%s), keeping its last read: %v", i+1, len(f.URLs), feedHost(u), err)
			}
			continue
		}
		fresh[u] = eps
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byURL == nil {
		f.byURL = map[string][]Episode{}
	}
	maps.Copy(f.byURL, fresh)
	byFile := map[string]Episode{}
	for _, u := range f.URLs {
		for _, ep := range f.byURL[u] {
			if _, ok := byFile[ep.File]; !ok {
				byFile[ep.File] = ep
			}
		}
	}
	released := make([]Episode, 0, len(byFile))
	for _, ep := range byFile {
		if !ep.Published.IsZero() {
			released = append(released, ep)
		}
	}
	sort.Slice(released, func(i, j int) bool {
		if !released[i].Published.Equal(released[j].Published) {
			return released[i].Published.Before(released[j].Published)
		}
		return released[i].File < released[j].File
	})
	f.byFile, f.released = byFile, released
}

// Episode returns the feed item whose enclosure names the file name. The name is matched
// decoded, as nginx logs a percent-encoded path and the feed keys its names decoded.
func (f *Feed) Episode(name string) (Episode, bool) {
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	ep, ok := f.byFile[name]
	return ep, ok
}

// Releases returns the episodes released from from to to, both included, oldest first
func (f *Feed) Releases(from, to time.Time) []Episode {
	f.mu.RLock()
	defer f.mu.RUnlock()
	i := sort.Search(len(f.released), func(i int) bool { return !f.released[i].Published.Before(from) })
	var res []Episode
	for ; i < len(f.released) && !f.released[i].Published.After(to); i++ {
		res = append(res, f.released[i])
	}
	return res
}

func (f *Feed) fetch(ctx context.Context, feedURL string) ([]Episode, error) {
	// requests go to the transport and redirects are followed here: http.Client would send the
	// feed's URL, token included, as Referer to the next host, and quote a Location that does
	// not parse in its error
	rt, timeout := http.DefaultTransport, fetchTimeout
	if f.Client != nil {
		if f.Client.Transport != nil {
			rt = f.Client.Transport
		}
		if f.Client.Timeout > 0 {
			timeout = f.Client.Timeout
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	target := feedURL
	for range maxRedirects + 1 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
		if err != nil {
			return nil, fmt.Errorf("make request: %w", withoutURL(err))
		}
		req.Header.Set("User-Agent", "rlb-stats")
		resp, err := rt.RoundTrip(req)
		if err != nil {
			return nil, fmt.Errorf("get: %w", withoutURL(err))
		}
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			loc, lerr := resp.Location()
			_ = resp.Body.Close()
			if lerr != nil {
				return nil, fmt.Errorf("status %s with a Location that does not parse", resp.Status)
			}
			target = loc.String()
			continue
		case http.StatusOK:
		default:
			_ = resp.Body.Close()
			return nil, fmt.Errorf("status %s", resp.Status)
		}
		defer resp.Body.Close() //nolint:errcheck // read-only body
		return parse(io.LimitReader(resp.Body, maxFeedSize))
	}
	return nil, fmt.Errorf("more than %d redirects", maxRedirects)
}

// withoutURL drops the URL a url.Error quotes, as a private feed's URL holds its token
func withoutURL(err error) error {
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		return uerr.Err
	}
	return err
}

// feedHost names a feed in the log by its host only, as a private feed keeps its token in the
// user, path or query of its URL
func feedHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "unparsable URL"
	}
	return u.Host
}

// parse reads the items of an RSS 2.0 feed that have an enclosure
func parse(r io.Reader) ([]Episode, error) {
	var doc struct {
		Items []struct {
			// every title element, itunes:title included: encoding/xml matches the tag in any
			// namespace, so the plain one is picked out below
			Titles []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:"title"`
			PubDate   string `xml:"pubDate"`
			Enclosure struct {
				URL string `xml:"url,attr"`
			} `xml:"enclosure"`
		} `xml:"channel>item"`
	}
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	res := make([]Episode, 0, len(doc.Items))
	for _, it := range doc.Items {
		name := enclosureFile(it.Enclosure.URL)
		if name == "" {
			continue
		}
		title := "" // the plain title, or the first namespaced one without it
		for _, t := range it.Titles {
			if t.XMLName.Space == "" {
				title = t.Text
				break
			}
			if title == "" {
				title = t.Text
			}
		}
		res = append(res, Episode{File: name, Title: strings.TrimSpace(title), Published: parseDate(it.PubDate)})
	}
	if len(res) == 0 {
		return nil, errors.New("no items with an enclosure")
	}
	return res, nil
}

// enclosureFile returns the base name of the URL's path, or "" when it names no file
func enclosureFile(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	name := path.Base(u.Path)
	if name == "." || name == "/" {
		return ""
	}
	return name
}

// dateLayouts are the pubDate forms of RFC 822 and RFC 1123: with or without the weekday, a
// four- or two-digit year, with or without seconds, and a numeric zone or a zone name, with
// one-digit days; and RFC 3339, which some feeds use
var dateLayouts = func() []string {
	var res []string
	for _, weekday := range []string{"Mon, ", ""} {
		for _, year := range []string{"2006", "06"} {
			for _, clock := range []string{"15:04:05", "15:04"} {
				for _, zone := range []string{"-0700", "MST"} {
					res = append(res, weekday+"_2 Jan "+year+" "+clock+" "+zone)
				}
			}
		}
	}
	return append(res, time.RFC3339)
}()

// rfc822Zones are the zone names RFC 822 defines besides UT and GMT, with their offsets in
// hours. time.Parse takes a zone name the server's location does not know as offset zero, and
// one it knows with the server's meaning, such as CST in Asia/Shanghai.
var rfc822Zones = map[string]int{"EST": -5, "EDT": -4, "CST": -6, "CDT": -5, "MST": -7, "MDT": -6, "PST": -8, "PDT": -7}

// parseDate returns the time of a pubDate, or zero when it matches no known layout
func parseDate(s string) time.Time {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.LastIndex(s, " ("); i > 0 && strings.HasSuffix(s, ")") {
		s = s[:i] // a comment after the zone, as in "-0600 (MDT)"
	}
	if rest, ok := strings.CutSuffix(s, " UT"); ok { // RFC 822's name for UTC, which time.Parse does not know
		s = rest + " UTC"
	}
	for _, layout := range dateLayouts {
		t, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		if name, _ := t.Zone(); strings.HasSuffix(layout, "MST") {
			if hours, ok := rfc822Zones[name]; ok {
				t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0,
					time.FixedZone(name, hours*3600))
			}
		}
		return t
	}
	return time.Time{}
}
