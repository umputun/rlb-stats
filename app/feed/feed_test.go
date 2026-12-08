package feed

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lgr "github.com/go-pkgz/lgr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rss(items ...string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>t</title>` +
		strings.Join(items, "") + `</channel></rss>`
}

func item(title, date, enclosure string) string {
	s := "<item><title>" + title + "</title>"
	if date != "" {
		s += "<pubDate>" + date + "</pubDate>"
	}
	if enclosure != "" {
		s += `<enclosure url="` + enclosure + `" type="audio/mpeg" length="1"/>`
	}
	return s + "</item>"
}

func TestParse(t *testing.T) {
	eps, err := parse(strings.NewReader(rss(
		item("Episode 2", "Sat, 05 Dec 2026 17:29:06 UTC", "https://cdn.example.com/files/ep2.mp3?src=rss"),
		item("No enclosure", "Sat, 28 Nov 2026 17:22:17 UTC", ""),
		item(" Bad date ", "yesterday", "https://cdn.example.com/ep1.mp3"),
		item("Root", "Sat, 21 Nov 2026 17:00:00 UTC", "https://cdn.example.com/"),
		item("&lt;b&gt;tags&lt;/b&gt; &amp; more", "Fri, 6 Nov 2026 09:05:00 -0500", "https://cdn.example.com/a%20b.mp3"),
	)))
	require.NoError(t, err)
	require.Len(t, eps, 3)

	assert.Equal(t, "ep2.mp3", eps[0].File, "query string is not part of the name")
	assert.Equal(t, "Episode 2", eps[0].Title)
	assert.True(t, time.Date(2026, 12, 5, 17, 29, 6, 0, time.UTC).Equal(eps[0].Published))

	assert.Equal(t, "ep1.mp3", eps[1].File)
	assert.Equal(t, "Bad date", eps[1].Title, "a bad date keeps the title")
	assert.True(t, eps[1].Published.IsZero())

	assert.Equal(t, "a b.mp3", eps[2].File, "the name is unescaped")
	assert.Equal(t, "<b>tags</b> & more", eps[2].Title, "the title is plain text, escaped by whoever shows it")
	assert.True(t, time.Date(2026, 11, 6, 14, 5, 0, 0, time.UTC).Equal(eps[2].Published))

	_, err = parse(strings.NewReader(rss()))
	require.Error(t, err, "a feed with no items is an error, so a broken read keeps the last good one")
	_, err = parse(strings.NewReader(rss(item("No enclosure", "Sat, 28 Nov 2026 17:22:17 UTC", ""))))
	require.Error(t, err, "and so is one with no enclosures")

	eps, err = parse(strings.NewReader(`<?xml version="1.0"?><rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>` +
		`<item><itunes:title>Short</itunes:title><title>Episode 931: Full</title><enclosure url="https://cdn.example.com/a.mp3"/></item>` +
		`<item><title>Episode 932: Full</title><itunes:title>Short</itunes:title><enclosure url="https://cdn.example.com/b.mp3"/></item>` +
		`<item><itunes:title>Only short</itunes:title><enclosure url="https://cdn.example.com/c.mp3"/></item>` +
		`</channel></rss>`))
	require.NoError(t, err)
	require.Len(t, eps, 3)
	assert.Equal(t, "Episode 931: Full", eps[0].Title, "the plain title wins over itunes:title before it")
	assert.Equal(t, "Episode 932: Full", eps[1].Title, "and after it")
	assert.Equal(t, "Only short", eps[2].Title, "itunes:title stands in without a plain one")
	_, err = parse(strings.NewReader("<html>not a feed"))
	require.Error(t, err)
}

func TestParseDate(t *testing.T) {
	want := time.Date(2026, 12, 5, 17, 29, 0, 0, time.UTC)
	tests := []struct {
		in   string
		want time.Time
	}{
		{in: "Sat, 05 Dec 2026 17:29:00 UTC", want: want},
		{in: "Sat, 05 Dec 2026 17:29:00 GMT", want: want},
		{in: "Sat, 05 Dec 2026 17:29:00 +0000", want: want},
		{in: "Sat, 5 Dec 2026 18:29:00 +0100", want: want},
		{in: "  Sat,  5 Dec 2026 17:29:00 GMT\n", want: want},
		{in: "Sat, 05 Dec 2026 12:29:00 EST", want: want},
		{in: "Sat, 05 Dec 2026 09:29:00 PST", want: want},
		{in: "Sat, 05 Dec 2026 17:29 GMT", want: want},
		{in: "05 Dec 2026 17:29:00 +0000", want: want},
		{in: "5 Dec 2026 18:29 +0100", want: want},
		{in: "5 Dec 2026 11:29 CST", want: want},
		{in: "Sat, 05 Dec 2026 17:29:00 UT", want: want},
		{in: "05 Dec 26 17:29:00 GMT", want: want},
		{in: "Sat, 05 Dec 26 17:29:00 +0000", want: want},
		{in: "2026-12-05T19:29:00+02:00", want: want},
		{in: "04 Feb 09 21:00 PST", want: time.Date(2009, 2, 5, 5, 0, 0, 0, time.UTC)},
		{in: "Sat, 05 Dec 2026 11:29:00 -0600 (MDT)", want: want},
		{in: "", want: time.Time{}},
		{in: "5 December 2026", want: time.Time{}},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got := parseDate(tc.in)
			assert.True(t, tc.want.Equal(got), "got %v", got)
		})
	}
}

func TestCleanURLs(t *testing.T) {
	assert.Equal(t, []string{"https://a.example.com/rss", "https://b.example.com/archive.rss"},
		CleanURLs([]string{"https://a.example.com/rss", " https://b.example.com/archive.rss\r", "", " "}))
	assert.Empty(t, CleanURLs([]string{""}), "an empty FEED_URL turns nothing on")
}

func TestParseDateServerZone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai") // where CST is China Standard Time
	require.NoError(t, err)
	saved := time.Local
	time.Local = shanghai
	defer func() { time.Local = saved }()
	got := parseDate("Sat, 05 Dec 2026 12:00:00 CST")
	assert.True(t, time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC).Equal(got), "RFC 822 CST is UTC-6, got %v", got)
}

func TestFeedRefresh(t *testing.T) {
	var mainBody atomic.Value
	mainBody.Store(rss(
		item("Two", "Sat, 12 Dec 2026 17:00:00 UTC", "https://cdn.example.com/ep2.mp3"),
		item("One, main feed", "Sat, 05 Dec 2026 17:00:00 UTC", "https://cdn.example.com/ep1.mp3"),
	))
	var mainFails atomic.Bool
	var agents atomic.Value
	agents.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents.Store(r.UserAgent())
		switch r.URL.Path {
		case "/main.rss":
			if mainFails.Load() {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprint(w, mainBody.Load())
		case "/archive.rss":
			_, _ = fmt.Fprint(w, rss(
				item("One, archive", "Sat, 05 Dec 2026 17:00:00 UTC", "https://cdn.example.com/ep1.mp3"),
				item("Zero", "Sat, 28 Nov 2026 17:00:00 UTC", "https://cdn.example.com/ep0.mp3"),
				item("Undated", "", "https://cdn.example.com/undated.mp3"),
				item("Twelve", "", "https://cdn.example.com/Episode%2012.mp3"),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := &Feed{URLs: []string{srv.URL + "/main.rss", srv.URL + "/archive.rss", srv.URL + "/missing.rss"}}
	_, ok := f.Episode("ep1.mp3")
	assert.False(t, ok, "nothing before the first read")
	assert.Empty(t, f.Releases(time.Time{}, time.Now().AddDate(10, 0, 0)))

	f.Refresh(context.Background())
	assert.Equal(t, "rlb-stats", agents.Load())
	ep, ok := f.Episode("ep1.mp3")
	require.True(t, ok)
	assert.Equal(t, "One, main feed", ep.Title, "the earlier listed feed wins")
	ep, ok = f.Episode("undated.mp3")
	require.True(t, ok)
	assert.True(t, ep.Published.IsZero())
	_, ok = f.Episode("missing.mp3")
	assert.False(t, ok)
	ep, ok = f.Episode("Episode%2012.mp3")
	require.True(t, ok, "nginx logs the name percent-encoded")
	assert.Equal(t, "Twelve", ep.Title)
	_, ok = f.Episode("Episode 12.mp3")
	assert.True(t, ok)

	files := func(eps []Episode) []string {
		res := make([]string, len(eps))
		for i, ep := range eps {
			res[i] = ep.File
		}
		return res
	}
	all := f.Releases(time.Time{}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	assert.Equal(t, []string{"ep0.mp3", "ep1.mp3", "ep2.mp3"}, files(all), "oldest first, undated left out")
	assert.Equal(t, []string{"ep1.mp3", "ep2.mp3"},
		files(f.Releases(time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC), time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC))),
		"both ends included")
	assert.Equal(t, []string{"ep1.mp3"},
		files(f.Releases(time.Date(2026, 11, 28, 17, 0, 0, 1, time.UTC), time.Date(2026, 12, 12, 16, 59, 0, 0, time.UTC))),
		"releases outside the range left out")

	// a failed read keeps the feed's last good episodes
	mainFails.Store(true)
	f.Refresh(context.Background())
	ep, ok = f.Episode("ep2.mp3")
	require.True(t, ok, "kept from the last good read")
	assert.Equal(t, "Two", ep.Title)

	// a good read replaces them, and the archive fills in what the main feed no longer lists
	mainFails.Store(false)
	mainBody.Store(rss(item("Three", "Sat, 19 Dec 2026 17:00:00 UTC", "https://cdn.example.com/ep3.mp3")))
	f.Refresh(context.Background())
	_, ok = f.Episode("ep2.mp3")
	assert.False(t, ok, "replaced by the new read")
	ep, ok = f.Episode("ep1.mp3")
	require.True(t, ok)
	assert.Equal(t, "One, archive", ep.Title)
	_, ok = f.Episode("ep3.mp3")
	assert.True(t, ok)
}

func TestFeedRefreshSizeLimit(t *testing.T) {
	saved := maxFeedSize
	maxFeedSize = 4 << 20
	defer func() { maxFeedSize = saved }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<?xml version="1.0"?><rss><channel><item><title>`)
		chunk := strings.Repeat("x", 1<<20)
		for range maxFeedSize>>20 + 1 {
			_, _ = fmt.Fprint(w, chunk)
		}
		_, _ = fmt.Fprint(w, `</title><enclosure url="https://cdn.example.com/big.mp3"/></item></channel></rss>`)
	}))
	defer srv.Close()
	f := &Feed{URLs: []string{srv.URL}}
	f.Refresh(context.Background())
	_, ok := f.Episode("big.mp3")
	assert.False(t, ok, "a feed over the size limit is not read")
}

func TestFeedRun(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprint(w, rss(item("One", "Sat, 05 Dec 2026 17:00:00 UTC", "https://cdn.example.com/ep1.mp3")))
	}))
	defer srv.Close()
	f := &Feed{URLs: []string{srv.URL}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.Run(ctx)
		close(done)
	}()
	require.Eventually(t, func() bool { _, ok := f.Episode("ep1.mp3"); return ok }, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	assert.Equal(t, int32(1), hits.Load(), "read once at start, the next read is 30 minutes later")
}

func TestFeedErrorsHideToken(t *testing.T) {
	var logged bytes.Buffer
	lgr.Setup(lgr.Out(&logged), lgr.Err(&logged))
	defer lgr.Setup()

	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close() // nothing listens there now
	f := &Feed{URLs: []string{
		"https://user:secret0@feeds.example.com:bad/feed.rss", // the port fails the request
		"https://feeds.example.com/private?token=secret1\r",   // a carriage return from an env file
		downURL + "/feed.rss?token=secret2",                   // nothing listening
		srv.URL + "/private/secret3/feed.rss",                 // a token in the path, answered 404
	}}
	f.Refresh(context.Background())
	out := logged.String()
	for i := range 4 {
		assert.NotContains(t, out, fmt.Sprintf("secret%d", i))
	}
	assert.Contains(t, out, "can't read feed 4 of 4 ("+strings.TrimPrefix(srv.URL, "http://")+")", "named by its place and host")
	assert.Contains(t, out, "can't read feed 1 of 4 (unparsable URL)")
	assert.Equal(t, 4, strings.Count(out, "keeping its last read"), "every failure is logged")
}

func TestFeedRedirects(t *testing.T) {
	var referers []string
	var mu sync.Mutex
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		referers = append(referers, r.Referer())
		mu.Unlock()
		_, _ = fmt.Fprint(w, rss(item("Moved", "Sat, 05 Dec 2026 17:00:00 UTC", "https://cdn.example.com/moved.mp3")))
	}))
	defer next.Close()
	hops := 0
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/private/secret4/feed.rss": // a token in the path, moved to another host
			http.Redirect(w, r, next.URL+"/feed.rss", http.StatusMovedPermanently)
		case "/bad/secret5/feed.rss":
			w.Header().Set("Location", "http://[secret5") // does not parse
			w.WriteHeader(http.StatusFound)
		default: // every other path redirects to itself
			hops++
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}
	}))
	defer first.Close()

	var logged bytes.Buffer
	lgr.Setup(lgr.Out(&logged), lgr.Err(&logged))
	defer lgr.Setup()
	f := &Feed{URLs: []string{first.URL + "/private/secret4/feed.rss", first.URL + "/bad/secret5/feed.rss", first.URL + "/loop.rss"}}
	f.Refresh(context.Background())

	ep, ok := f.Episode("moved.mp3")
	require.True(t, ok, "the redirect is followed")
	assert.Equal(t, "Moved", ep.Title)
	assert.Equal(t, []string{""}, referers, "the next host gets no Referer, which would carry the token")
	out := logged.String()
	assert.NotContains(t, out, "secret4")
	assert.NotContains(t, out, "secret5", "a Location that does not parse is not quoted")
	assert.Contains(t, out, "Location that does not parse")
	assert.Contains(t, out, "more than 10 redirects")
	assert.Equal(t, 11, hops, "the first request and ten redirects")
}
