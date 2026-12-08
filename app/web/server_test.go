package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/geo"
	"github.com/umputun/rlb-stats/app/store"
)

func TestServerDashboard(t *testing.T) {
	goodServer, goodTeardown := startupT(t, false)
	defer goodTeardown()

	client := http.Client{}

	t.Run("GET / returns full HTML page", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/html")
		assert.Contains(t, string(body), "<!DOCTYPE html>")
		assert.Contains(t, string(body), "<title>RLB Stats</title>")
		assert.Contains(t, string(body), "id=\"dashboard\"")
		assert.Contains(t, string(body), "Downloads")
	})

	t.Run("GET /fragment/dashboard returns HTML fragment", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/fragment/dashboard?period=1h")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/html")
		assert.NotContains(t, string(body), "<!DOCTYPE html>")
		assert.NotContains(t, string(body), "<html")
		assert.Contains(t, string(body), "Downloads")
	})

	t.Run("GET /fragment/dashboard?period=all works with TimeRange", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/fragment/dashboard?period=all")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, string(body), "Downloads")
	})

	t.Run("GET /fragment/dashboard with invalid period returns 400", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/fragment/dashboard?period=99h")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("GET / with default period renders 24h", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		// the 24h button should have aria-current="true"
		assert.Contains(t, string(body), "aria-current")
	})

	t.Run("GET /static/charts.js returns JS file", func(t *testing.T) {
		resp, err := client.Get(goodServer.URL + "/static/charts.js")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, string(body), "initCharts")
		assert.Contains(t, string(body), "htmx:after:settle")
	})

	t.Run("GET /static/charts.js for several ranges returns the whole file", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, goodServer.URL+"/static/charts.js", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Range", "bytes=0-1,5-8")
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode, "singleRange drops a Range header with several ranges")
		assert.Contains(t, string(body), "initCharts")
	})

	t.Run("GET /favicon.ico for several ranges returns the whole file", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, goodServer.URL+"/favicon.ico", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Range", "bytes=0-1,5-8")
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("GET /static/charts.js for one range still returns the range", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, goodServer.URL+"/static/charts.js", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Range", "bytes=0-1")
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusPartialContent, resp.StatusCode)
		assert.Equal(t, "//", string(body))
	})
}

func TestServerDashboardBadEngine(t *testing.T) {
	badServer, badTeardown := startupT(t, true)
	defer badTeardown()

	client := http.Client{}

	t.Run("GET / with bad engine returns 500", func(t *testing.T) {
		resp, err := client.Get(badServer.URL + "/")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Contains(t, string(body), "failed to load dashboard data")
	})

	t.Run("GET /fragment/dashboard with bad engine returns 500", func(t *testing.T) {
		resp, err := client.Get(badServer.URL + "/fragment/dashboard?period=all")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Contains(t, string(body), "failed to load dashboard data")
	})
}

func TestServerAPI(t *testing.T) {
	goodServer, goodTeardown := startupT(t, false)
	defer goodTeardown()
	badServer, badTeardown := startupT(t, true)
	defer badTeardown()

	startTime := time.Time{}.Format(time.RFC3339)
	endTime := time.Unix(0, 0).Format(time.RFC3339)
	var testData = []struct {
		ts           *httptest.Server
		url          string
		responseCode int
		candles      []store.Candle
		result       string
		method       string
		body         io.Reader
	}{
		{ts: goodServer, url: "/api/candle", responseCode: http.StatusBadRequest,
			result: "{\"error\":\"no 'from' field passed\"}\n"},
		{ts: goodServer, url: "/api/candle?from=bad", responseCode: http.StatusBadRequest,
			result: "{\"error\":\"can't parse 'from' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&to=bad", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"can't parse 'to' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&aggregate=bad", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"can't parse 'aggregate' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&aggregate=-5m", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"invalid 'aggregate' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&aggregate=0s", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"invalid 'aggregate' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&max_points=0", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"invalid 'max_points' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&max_points=-1", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"invalid 'max_points' field\"}\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&max_points=256", startTime), responseCode: http.StatusOK,
			candles: []store.Candle{storedCandle}},
		// aggregate wins over max_points, so an otherwise-rejected max_points is never parsed
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&aggregate=5m&max_points=0", startTime), responseCode: http.StatusOK,
			candles: []store.Candle{storedCandle}},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&max_points=200", startTime), responseCode: http.StatusOK,
			candles: []store.Candle{storedCandle}},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&to=%v", startTime, startTime), responseCode: http.StatusOK,
			result: "[]\n"},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v", startTime), responseCode: http.StatusOK,
			candles: []store.Candle{storedCandle}},
		{ts: goodServer, url: fmt.Sprintf("/api/candle?from=%v&files=bad", startTime), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"can't parse 'files' field\"}\n"},
		{ts: badServer, url: fmt.Sprintf("/api/candle?from=%v&to=%v&aggregate=5m&max_points=10", startTime, url.QueryEscape(endTime)), responseCode: http.StatusBadRequest,
			result: "{\"error\":\"can't load candles\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			result: "{\"error\":\"Problem decoding JSON\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{}`)),
			result: "{\"error\":\"missing field in JSON: ts\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body: bytes.NewReader([]byte(
				`{"from_ip":"127.0.0.1","file_name":"rt_test.mp3","dest":"test","ts":"2026-12-07T10:00:00+24:00"}`)),
			result: "{\"error\":\"time zone offset out of range in ts\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"ts":"1970-01-01T01:01:00+01:00"}`)),
			result: "{\"error\":\"missing field in JSON: dest\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"from_ip":"127.0.0.1","file_name":"rt_test.mp3","dest":"all","ts":"1970-01-01T01:01:00+01:00"}`)),
			result: "{\"error\":\"dest 'all' is reserved\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"ts":"1970-01-01T01:01:00+01:00","dest":"test"}}`)),
			result: "{\"error\":\"missing field in JSON: file_name\"}\n"},
		{ts: goodServer, url: "/api/insert", responseCode: http.StatusBadRequest, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"ts":"1970-01-01T01:01:00+01:00","file_name":"rt_test.mp3","dest":"test"}`)),
			result: "{\"error\":\"missing field in JSON: from_ip\"}\n"},
		{ts: badServer, url: "/api/insert", responseCode: http.StatusOK, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"from_ip":"127.0.0.1","file_name":"rt_test.mp3","dest":"new_node","ts":"1970-01-01T01:01:00+01:00"}`)),
			result: "{\"result\":\"ok\"}\n"},
		{ts: badServer, url: "/api/insert", responseCode: http.StatusInternalServerError, method: http.MethodPost,
			body:   bytes.NewReader([]byte(`{"from_ip":"127.0.0.1","file_name":"rt_test.mp3","dest":"new_node","ts":"1970-01-01T01:00:00+01:00"}`)),
			result: "{\"error\":\"Problem saving LogRecord\"}\n"},
	}
	client := http.Client{}
	for i, x := range testData {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if x.method == "" {
				x.method = http.MethodGet
			}
			req, err := http.NewRequest(x.method, x.ts.URL+x.url, x.body)
			require.NoError(t, err, i)
			b, err := client.Do(req)
			require.NoError(t, err, i)
			defer b.Body.Close()
			body, err := io.ReadAll(b.Body)
			require.NoError(t, err, i)
			if x.result != "" {
				assert.Equal(t, x.result, string(body), i)
			}
			if x.candles != nil {
				var candles []store.Candle
				err = json.Unmarshal(body, &candles)
				if err != nil {
					require.NoError(t, err, "problem parsing response body: %s", string(body))
				}
				for j := range candles {
					candles[j].StartMinute = candles[j].StartMinute.Local() // a machine running in UTC decodes the time in time.UTC
				}
				assert.Equal(t, x.candles, candles, i)
			}
			assert.Equal(t, x.responseCode, b.StatusCode, string(body))
		})
	}
}

func TestServerRunShutdown(t *testing.T) {
	storage, teardown := startupEngine(t, false)
	defer teardown()

	srv := &Server{
		address:    "127.0.0.1",
		Engine:     storage,
		Aggregator: &store.Aggregator{},
		Port:       0, // will use address from test
		Version:    "test",
	}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	// give server time to start
	time.Sleep(50 * time.Millisecond)

	// cancel context to trigger shutdown
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err, "graceful shutdown is not an error")
	case <-time.After(3 * time.Second):
		t.Fatal("server did not shut down within 3 seconds")
	}
}

func TestServerRunListenError(t *testing.T) {
	storage, teardown := startupEngine(t, false)
	defer teardown()

	// occupy a port so the server cannot bind to it
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	srv := &Server{
		address:    "127.0.0.1",
		Engine:     storage,
		Aggregator: &store.Aggregator{},
		Port:       ln.Addr().(*net.TCPAddr).Port,
		Version:    "test",
	}

	ctx := t.Context()

	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.ErrorContains(t, err, "address already in use")
	case <-time.After(time.Second):
		t.Fatal("Run did not return a listen error within a second")
	}
}

func TestServerWebappDirOverride(t *testing.T) {
	storage, engineTeardown := startupEngine(t, false)
	defer engineTeardown()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates", "partials"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "static"), 0o750))

	// minimal set of templates, enough to render the dashboard from disk
	embedded := []string{"layout.html", "dashboard.html"}
	for _, name := range embedded {
		data, err := templateFS.ReadFile("templates/" + name)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", name), data, 0o600))
	}
	partials, err := templateFS.ReadDir("templates/partials")
	require.NoError(t, err)
	for _, p := range partials {
		data, e := templateFS.ReadFile("templates/partials/" + p.Name())
		require.NoError(t, e)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "partials", p.Name()), data, 0o600))
	}
	// mark the on-disk copy so the response tells the two apart
	layout := filepath.Join(dir, "templates", "layout.html")
	data, err := os.ReadFile(layout) //nolint:gosec // path built from t.TempDir
	require.NoError(t, err)
	marked := bytes.Replace(data, []byte("<h1>RLB Stats</h1>"), []byte("<h1>RLB Stats from disk</h1>"), 1)
	require.NotEqual(t, data, marked, "marker anchor present in the embedded layout")
	require.NoError(t, os.WriteFile(layout, marked, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "static", "charts.js"), []byte("// from disk\n"), 0o600))

	srv := &Server{address: "127.0.0.1", Engine: storage, Aggregator: &store.Aggregator{},
		Port: 9999, Version: "test_version", WebappDir: dir}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "from disk", "templates served from the directory, not the binary")

	sresp, err := http.Get(ts.URL + "/static/charts.js")
	require.NoError(t, err)
	defer sresp.Body.Close()
	sbody, err := io.ReadAll(sresp.Body)
	require.NoError(t, err)
	assert.Equal(t, "// from disk\n", string(sbody), "static assets served from the directory")
}

func TestServerWebappDirConfined(t *testing.T) {
	storage, engineTeardown := startupEngine(t, false)
	defer engineTeardown()

	outside := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(outside, []byte("top secret"), 0o600))

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "static"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o750))
	// symlinks pointing out of the override directory must not be followed
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "static", "secret.txt")))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "templates", "layout.html")))

	srv := &Server{address: "127.0.0.1", Engine: storage, Aggregator: &store.Aggregator{},
		Port: 9999, Version: "test_version", WebappDir: dir}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/static/secret.txt")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "file outside the override directory not served")
	assert.NotContains(t, string(body), "top secret")

	// the escaping layout.html can't be parsed either, the embedded templates render instead
	presp, err := http.Get(ts.URL + "/")
	require.NoError(t, err)
	defer presp.Body.Close()
	pbody, err := io.ReadAll(presp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, presp.StatusCode)
	assert.NotContains(t, string(pbody), "top secret")
	assert.Contains(t, string(pbody), "Download History", "embedded templates used")
}

func TestServerWebappDirPartialStatic(t *testing.T) {
	storage, engineTeardown := startupEngine(t, false)
	defer engineTeardown()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "static"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "static", "favicon.ico"), []byte("disk icon"), 0o600))

	srv := &Server{address: "127.0.0.1", Engine: storage, Aggregator: &store.Aggregator{},
		Port: 9999, Version: "test_version", WebappDir: dir}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	// the file the directory provides comes from disk
	iresp, err := http.Get(ts.URL + "/favicon.ico")
	require.NoError(t, err)
	defer iresp.Body.Close()
	ibody, err := io.ReadAll(iresp.Body)
	require.NoError(t, err)
	assert.Equal(t, "disk icon", string(ibody))

	// the one it doesn't still comes from the binary
	cresp, err := http.Get(ts.URL + "/static/charts.js")
	require.NoError(t, err)
	defer cresp.Body.Close()
	cbody, err := io.ReadAll(cresp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, cresp.StatusCode, "missing file falls back to the embedded copy")
	assert.Contains(t, string(cbody), "echarts", "embedded charts.js served")
}

func TestServerWebappDirFallback(t *testing.T) {
	storage, engineTeardown := startupEngine(t, false)
	defer engineTeardown()

	t.Run("missing directory falls back to embedded", func(t *testing.T) {
		srv := &Server{address: "127.0.0.1", Engine: storage, Aggregator: &store.Aggregator{},
			Port: 9999, Version: "test_version", WebappDir: filepath.Join(t.TempDir(), "absent")}
		ts := httptest.NewServer(srv.routes())
		defer ts.Close()

		resp, err := http.Get(ts.URL + "/")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("unparsable templates fall back to embedded", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "layout.html"), []byte("{{define"), 0o600))

		srv := &Server{address: "127.0.0.1", Engine: storage, Aggregator: &store.Aggregator{},
			Port: 9999, Version: "test_version", WebappDir: dir}
		ts := httptest.NewServer(srv.routes())
		defer ts.Close()

		resp, err := http.Get(ts.URL + "/")
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, string(body), "Download History", "embedded templates used when the directory is broken")
	})
}

func startupT(t *testing.T, badEngine bool) (ts *httptest.Server, teardown func()) {
	storage, engineTeardown := startupEngine(t, badEngine)

	srv := &Server{
		address:    "127.0.0.1",
		Engine:     storage,
		Aggregator: &store.Aggregator{},
		Port:       9999,
		Version:    "test_version",
	}

	ts = httptest.NewServer(srv.routes())

	teardown = func() {
		ts.Close()
		engineTeardown()
	}

	return ts, teardown
}

func TestServerDashboardNodes(t *testing.T) {
	minute := time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
	files := func(n int) map[string]int { return map[string]int{"/ep1.mp3": n} }
	serve := func(t *testing.T, nodes map[string]store.Info) *httptest.Server {
		t.Helper()
		engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
		require.NoError(t, err)
		require.NoError(t, engine.Save(store.Candle{StartMinute: minute, Nodes: nodes}))
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
		t.Cleanup(ts.Close)
		return ts
	}
	get := func(t *testing.T, url string) (status int, body string) {
		t.Helper()
		resp, err := http.Get(url) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(b)
	}

	t.Run("single node: no selector, no nodes table", func(t *testing.T) {
		ts := serve(t, map[string]store.Info{
			store.AllNode:     {Volume: 5, Files: files(5)},
			"cdn.radio-t.com": {Volume: 5},
		})
		status, body := get(t, ts.URL+"/fragment/dashboard?period=1h")
		require.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, `name="node"`)
		assert.NotContains(t, body, "<h2>Nodes</h2>")
		assert.Contains(t, body, "<h2>Top Files</h2>")
		assert.Contains(t, body, "<h3>5</h3>")

		status, _ = get(t, ts.URL+"/fragment/dashboard?period=1h&node=cdn.radio-t.com")
		assert.Equal(t, http.StatusBadRequest, status, "a single node is not selectable")
	})

	multi := map[string]store.Info{
		store.AllNode:     {Volume: 8, Files: files(8)},
		"cdn.radio-t.com": {Volume: 5},
		"radio-t.com":     {Volume: 3},
	}

	t.Run("several nodes: aggregate by default, selector and table shown", func(t *testing.T) {
		ts := serve(t, multi)
		status, body := get(t, ts.URL+"/fragment/dashboard?period=1h")
		require.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, `name="node"`)
		// a failed request swaps nothing, so the selector goes back to the node the page shows
		assert.Contains(t, body, `hx-on::finally:request="if(ctx.status!=='swapped'||ctx.response.status>=400)for(const o of this.options)o.selected=o.defaultSelected"`)
		assert.Contains(t, body, `<option value="" selected>All nodes</option>`)
		assert.Contains(t, body, `<option value="cdn.radio-t.com">cdn.radio-t.com</option>`)
		assert.Contains(t, body, `<option value="radio-t.com">radio-t.com</option>`)
		assert.Contains(t, body, "<h2>Nodes</h2>")
		assert.Contains(t, body, "<h2>Top Files</h2>")
		assert.Contains(t, body, "<h3>8</h3>")
		assert.NotContains(t, body, "<h3>3</h3>")
	})

	t.Run("several nodes: one node selected narrows the counts", func(t *testing.T) {
		ts := serve(t, multi)
		status, body := get(t, ts.URL+"/fragment/dashboard?period=1h&node=radio-t.com")
		require.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, `<option value="radio-t.com" selected>radio-t.com</option>`)
		assert.Contains(t, body, "<h3>3</h3>")
		assert.NotContains(t, body, "<h3>8</h3>")
		assert.NotContains(t, body, "<h2>Top Files</h2>", "files are stored for the aggregate only")
		assert.Contains(t, body, "counted across all nodes")
		assert.Contains(t, body, `period=12h&node=radio-t.com`, "period buttons keep the node")
	})

	t.Run("several nodes: a node name with query characters survives a period switch", func(t *testing.T) {
		ts := serve(t, map[string]store.Info{
			store.AllNode:   {Volume: 8, Files: files(8)},
			"a&b+c.example": {Volume: 5},
			"radio-t.com":   {Volume: 3},
		})
		status, body := get(t, ts.URL+"/fragment/dashboard?period=1h&node="+url.QueryEscape("a&b+c.example"))
		require.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "<h3>5</h3>")
		assert.Contains(t, body, `period=12h&node=a%26b%2Bc.example&horizon=7d"`, "the node name is query-encoded in the period buttons")
	})

	t.Run("several nodes: node=all is the aggregate, unknown node is rejected", func(t *testing.T) {
		ts := serve(t, multi)
		status, body := get(t, ts.URL+"/fragment/dashboard?period=1h&node=all")
		require.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "<h3>8</h3>")
		status, _ = get(t, ts.URL+"/fragment/dashboard?period=1h&node=nope")
		assert.Equal(t, http.StatusBadRequest, status)
	})
}

func TestServerDashboardLongPeriodsAndTable(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	old := time.Now().Add(-200 * 24 * time.Hour).Truncate(time.Minute)
	recent := time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
	require.NoError(t, engine.Save(store.Candle{StartMinute: old, Nodes: map[string]store.Info{store.AllNode: {Volume: 7}}}))
	require.NoError(t, engine.Save(store.Candle{StartMinute: recent, Nodes: map[string]store.Info{store.AllNode: {Volume: 2}}}))
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
	defer ts.Close()

	tests := []struct {
		period    string
		wantTimes []time.Time // candles expected in the table's buckets, newest first
	}{
		{period: "30d", wantTimes: []time.Time{recent}},
		{period: "90d", wantTimes: []time.Time{recent}},
		{period: "1y", wantTimes: []time.Time{recent, old}},
	}
	for _, tc := range tests {
		t.Run(tc.period, func(t *testing.T) {
			resp, err := http.Get(ts.URL + "/fragment/dashboard?period=" + tc.period) //nolint:gosec,noctx // test server url
			require.NoError(t, err)
			b, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			body := string(b)
			assert.Contains(t, body, `period=90d&`)
			assert.Contains(t, body, `period=1y&`)
			assert.Contains(t, body, `aria-current="true" class="contrast">`+tc.period+`</button>`)
			// each wanted candle lies in its own bucket, listed newest first: the bucket that holds
			// wantTimes[i] starts at or before it and after wantTimes[i+1]
			var starts []time.Time
			for _, m := range regexp.MustCompile(`<time datetime="([^"]+)"`).FindAllStringSubmatch(body, -1) {
				ts, perr := time.Parse(time.RFC3339, m[1])
				require.NoError(t, perr)
				starts = append(starts, ts)
			}
			require.Len(t, starts, len(tc.wantTimes), "one table row per bucket")
			for i, want := range tc.wantTimes {
				assert.False(t, starts[i].After(want), "bucket %d starts after its candle", i)
				if i+1 < len(tc.wantTimes) {
					assert.True(t, starts[i].After(tc.wantTimes[i+1]), "bucket %d is not newer than the next", i)
				}
			}
		})
	}
}

func TestServerDashboardPartialBars(t *testing.T) {
	// a fixed midday clock keeps the fixture's candles in the buckets the assertions name
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
	rows := func(t *testing.T, period string, candles ...time.Time) (partial []bool, body string) {
		t.Helper()
		engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
		require.NoError(t, err)
		for _, at := range candles {
			// RLB candles carry no byte count
			require.NoError(t, engine.Save(store.Candle{StartMinute: at, Nodes: map[string]store.Info{store.AllNode: {Volume: 1}}}))
		}
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, Location: time.Local,
			now: func() time.Time { return now }}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=" + period) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body = string(b)
		for _, m := range regexp.MustCompile(`<time datetime="[^"]+"[^>]*>[^<]*</time>( <small[^>]*>partial</small>)?</td>`).
			FindAllStringSubmatch(body, -1) {
			partial = append(partial, m[1] != "")
		}
		return partial, body
	}
	// the afternoon 90 days before is inside the period in any zone, summer time included, and
	// after the midnight the oldest day bucket starts at
	oldest := time.Date(2026, 9, 8, 15, 0, 0, 0, time.Local)
	middle := time.Date(2026, 10, 20, 13, 0, 0, 0, time.Local)
	recent := now.Add(-time.Hour)

	t.Run("90d: the oldest day starts before the period and today is in progress", func(t *testing.T) {
		partial, body := rows(t, "90d", oldest, middle, recent)
		assert.Equal(t, []bool{true, false, true}, partial, "newest first")
		assert.Equal(t, 2, strings.Count(body, `"itemStyle":{"opacity":0.4}`), "partial bars are faded in the chart")
		assert.NotContains(t, body, "<td>0 B</td>", "a bucket without a byte count shows no bandwidth")
		assert.Contains(t, body, "<td>&ndash;</td>")
	})

	t.Run("all: the oldest bar holds the oldest data, so only today is partial", func(t *testing.T) {
		partial, body := rows(t, "all", oldest, middle, recent)
		assert.Equal(t, []bool{true, false, false}, partial, "newest first")
		assert.Equal(t, 1, strings.Count(body, `"itemStyle":{"opacity":0.4}`))
	})
}

func TestServerDashboardCountryNames(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	require.NoError(t, engine.Save(store.Candle{StartMinute: time.Now().Add(-10 * time.Minute).Truncate(time.Minute),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 3, Countries: map[string]int{"DE": 2, "ZZ": 1}}}}))
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Contains(t, string(b), "<td>Germany <small>DE</small></td>")
	assert.Contains(t, string(b), "<td>ZZ</td>", "an unknown code is shown once, as it is")
}

func TestServerDashboardApps(t *testing.T) {
	minute := time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
	page := func(t *testing.T, query string, candles ...store.Candle) string {
		t.Helper()
		engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
		require.NoError(t, err)
		for _, c := range candles {
			require.NoError(t, engine.Save(c))
		}
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?" + query) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return string(b)
	}
	withApps := store.Candle{StartMinute: minute, Nodes: map[string]store.Info{
		store.AllNode: {Volume: 4, Files: map[string]int{"/e.mp3": 4}, Apps: map[string]int{"Overcast": 3, store.UnknownApp: 1}},
		"cdn":         {Volume: 4}}}
	before := store.Candle{StartMinute: minute.Add(-time.Minute), Nodes: map[string]store.Info{
		store.AllNode: {Volume: 2, Files: map[string]int{"/e.mp3": 2}}, "cdn": {Volume: 2}}}

	older := store.Candle{StartMinute: minute.Add(-2 * time.Hour), Nodes: map[string]store.Info{
		store.AllNode: {Volume: 4, Files: map[string]int{"/e.mp3": 4}, Apps: map[string]int{"Castro": 4}}, "cdn": {Volume: 4}}}
	body := page(t, "period=1h", withApps, older)
	assert.Contains(t, body, "<h2>Top Apps</h2>")
	assert.NotContains(t, body, "Castro", "apps outside the period are left out")
	assert.Contains(t, body, "<td>Overcast</td>\n                <td>3</td>\n                <td>75.0%</td>")
	assert.Contains(t, body, "<td>Unrecognised</td>")
	assert.NotContains(t, body, "downloads have an app", "every download has an app")

	body = page(t, "period=1h", store.Candle{StartMinute: minute, Nodes: map[string]store.Info{
		store.AllNode: {Volume: 1, Apps: map[string]int{"<b>x</b> & y": 1}}, "cdn": {Volume: 1}}})
	assert.Contains(t, body, "<td>&lt;b&gt;x&lt;/b&gt; &amp; y</td>", "app names are escaped")

	body = page(t, "period=1h", withApps, before)
	assert.Contains(t, body, "4 of the period's 6 downloads have an app")
	body = page(t, "period=all", withApps, older)
	assert.Contains(t, body, "<td>Castro</td>\n                <td>4</td>\n                <td>50.0%</td>")

	assert.NotContains(t, page(t, "period=1h", before), "Top Apps", "no apps stored, no panel")
	body = page(t, "period=1h&node=cdn", withApps, store.Candle{StartMinute: minute, Nodes: map[string]store.Info{"other": {Volume: 1}}})
	assert.NotContains(t, body, "Top Apps", "apps are counted for the aggregate only")
}

func TestServerDashboardGeoCredit(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	require.NoError(t, engine.Save(store.Candle{StartMinute: time.Now().Add(-10 * time.Minute).Truncate(time.Minute),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 2, Countries: map[string]int{"DE": 2}}}}))
	page := func(t *testing.T, credit geo.Credit) string {
		t.Helper()
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, GeoCredit: credit}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return string(b)
	}
	assert.Contains(t, page(t, geo.Credit{Text: "IP geolocation by", Link: "DB-IP", URL: "https://db-ip.com"}),
		`<small>IP geolocation by <a href="https://db-ip.com">DB-IP</a></small>`, "the database's licence asks for a link")
	assert.NotContains(t, page(t, geo.Credit{}), "IP geolocation by", "no database, no credit")
}

func TestServerVelocity(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	start := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Minute)
	release := time.Now().Add(-3 * 24 * time.Hour).Truncate(time.Minute)
	save := func(at time.Time, file string, n int) {
		require.NoError(t, engine.Save(store.Candle{StartMinute: at,
			Nodes: map[string]store.Info{store.AllNode: {Volume: n, Files: map[string]int{file: n}}}}))
	}
	save(start, "/old.mp3", 1)
	save(release, "/rt_podcast935.mp3", 50)
	save(release.Add(26*time.Hour), "/rt_podcast935.mp3", 7)
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
	defer ts.Close()

	get := func(url string) (int, string) {
		resp, err := http.Get(ts.URL + url) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(b)
	}

	status, body := get("/fragment/dashboard?period=24h")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `<section id="velocity">`)
	assert.Contains(t, body, `<td><a href="/episode?file=rt_podcast935.mp3">rt_podcast935</a></td>`)
	assert.Contains(t, body, "<td>50</td>", "24-hour count")
	assert.Contains(t, body, "<td>57</td>", "48-hour count")
	assert.NotContains(t, body, "<td>old</td>", "a file downloaded on the history's first day is not a release")

	status, body = get("/fragment/dashboard?period=30d&horizon=48h")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `aria-current="true" class="contrast">48h</button>`)
	assert.Contains(t, body, `"max":48`)
	assert.Contains(t, body, `period=12h&horizon=48h"`, "period buttons keep the horizon")
	assert.Contains(t, body, `period=30d&horizon=24h"`, "horizon buttons keep the period")

	status, _ = get("/fragment/dashboard?horizon=3d")
	assert.Equal(t, http.StatusBadRequest, status)
}
