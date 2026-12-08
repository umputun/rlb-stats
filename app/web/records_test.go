package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

func TestServerRecords(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t0 := now.Add(-time.Hour)
	require.NoError(t, engine.SaveBatch(store.Batch{Records: []store.Record{
		{End: t0, Duration: 1500, Timed: true, File: "/rt_podcast931.mp3", Host: "cdn.radio-t.com", Status: 206, Bytes: 1234,
			Range: "bytes=0-", Listener: "abc", App: "Overcast", Kind: "app", Device: "mobile", Country: "DE", City: "Berlin",
			LatLon: &[2]float64{52.52, 13.4}, Counted: true, WindowAge: 300000},
		{End: t0.Add(time.Minute), File: "/", Status: 200, Listener: "def", Stream: true},
		{End: t0.Add(2 * time.Minute), File: "/rt_podcast932.mp3", Status: 200, Listener: "ghi"},
	}}))
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, RecordPages: engine,
		now: func() time.Time { return now }}).routes())
	defer ts.Close()
	get := func(query string) (int, RecordsPage, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/records?" + query) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		var page RecordsPage
		if resp.StatusCode == http.StatusOK {
			require.NoError(t, json.Unmarshal(b, &page))
		}
		return resp.StatusCode, page, string(b)
	}

	code, page, body := get("from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&limit=2")
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, page.Records, 2)
	assert.Contains(t, body, `"listener":"abc"`, "the listener hash is returned")
	assert.Contains(t, body, `"lat":52.52,"lon":13.4`, "and the coordinates")
	assert.Contains(t, body, `"duration_ms":1500`)
	assert.Contains(t, body, `"window_age_ms":300000`, "with what applying the counting rule again needs")
	assert.Equal(t, "def", page.Records[1].Listener)
	assert.Nil(t, page.Records[1].DurationMs, "no request time logged, none returned")
	assert.True(t, page.Records[1].Stream)
	require.NotEmpty(t, page.Next)

	code, page, body = get("from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&limit=2&next=" + page.Next)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, page.Records, 1)
	assert.Equal(t, "ghi", page.Records[0].Listener)
	assert.Empty(t, page.Next, "the last page")
	assert.NotContains(t, body, `"next":""`)

	code, page, _ = get("from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&to=" + url.QueryEscape(t0.Add(time.Minute).Format(time.RFC3339)))
	require.Equal(t, http.StatusOK, code)
	require.Len(t, page.Records, 1, "to is excluded")

	code, page, body = get("from=" + url.QueryEscape(now.Format(time.RFC3339)) + "&to=" + url.QueryEscape(now.Add(time.Hour).Format(time.RFC3339)))
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, page.Records)
	assert.Contains(t, body, `"records":[]`, "an empty page is a list, not null")

	for _, bad := range []string{"", "from=bad", "from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&to=bad",
		"from=" + url.QueryEscape(now.Format(time.RFC3339)) + "&to=" + url.QueryEscape(t0.Format(time.RFC3339)),
		"from=1960-01-01T00:00:00Z", "from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&limit=0",
		"from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&limit=10001",
		"from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&next=zz", "from=" + url.QueryEscape(t0.Format(time.RFC3339)) + "&next=00"} {
		code, _, _ = get(bad)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}

	plain := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
	defer plain.Close()
	resp, err := http.Get(plain.URL + "/api/records?from=" + url.QueryEscape(t0.Format(time.RFC3339))) //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "no records outside nginx tail mode")
}
