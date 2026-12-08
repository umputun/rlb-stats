package web

import (
	"bytes"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lgr "github.com/go-pkgz/lgr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// embeddedMapCodes reads the codes of the map compiled into the binary
func embeddedMapCodes() map[string]bool {
	return (&Server{}).mapCodes()
}

func TestWorldMapCodes(t *testing.T) {
	codes := embeddedMapCodes()
	require.Greater(t, len(codes), 170, "the embedded map parses")
	for code := range codes {
		_, known := countryNames[code]
		assert.True(t, known, "map code %q has a country name, so its tooltip and data match", code)
	}
	assert.False(t, codes["-99"], "no feature without a code")
	assert.False(t, codes["SG"], "Singapore is too small for the map")
}

func TestBuildCountryMap(t *testing.T) {
	m := buildCountryMap([]CountryStats{
		{Code: "RU", Name: "Russia", Count: 12345},
		{Code: "DE", Name: "Germany", Count: 10},
		{Code: "SG", Name: "Singapore", Count: 7},
		{Code: "MT", Name: "Malta", Count: 1},
		{Code: "ZZ", Name: "ZZ", Count: 1}, // no such country: the table shows it, the note leaves it out
	}, embeddedMapCodes(), nil)
	assert.Equal(t, []string{"Malta", "Singapore"}, m.Unmapped)
	opt, s, _ := decodeMap(t, m.JSON)
	assert.Equal(t, []echartsPiece{
		{Min: 1, Max: 9, Label: "1–9"}, {Min: 10, Max: 99, Label: "10–99"}, {Min: 100, Max: 999, Label: "100–999"},
		{Min: 1000, Max: 9999, Label: "1,000–9,999"}, {Min: 10000, Max: 99999, Label: "10,000–99,999"},
	}, opt.VisualMap.Pieces, "decade bands up to the busiest country")
	assert.Equal(t, "world", opt.Geo.Map)
	assert.Equal(t, "Germany", opt.Geo.NameMap["DE"])
	assert.Equal(t, 0, s.GeoIndex)
	assert.Len(t, s.Data, len(embeddedMapCodes()), "every country on the map has an item, so none shows NaN")
	values := map[string]int{}
	for _, d := range s.Data {
		values[d.Name] = d.Value
	}
	assert.Equal(t, 12345, values["Russia"])
	assert.Equal(t, 10, values["Germany"])
	assert.Equal(t, 0, values["Brazil"])
	assert.NotContains(t, values, "Singapore")

	edge, _, _ := decodeMap(t, buildCountryMap([]CountryStats{{Code: "DE", Name: "Germany", Count: 1000}}, embeddedMapCodes(), nil).JSON)
	assert.Equal(t, echartsPiece{Min: 1000, Max: 9999, Label: "1,000–9,999"}, edge.VisualMap.Pieces[len(edge.VisualMap.Pieces)-1],
		"a count that starts a decade gets its band")

	empty := buildCountryMap([]CountryStats{{Code: "SG", Name: "Singapore", Count: 3}}, embeddedMapCodes(), nil)
	assert.Empty(t, empty.JSON, "no country on the map has downloads, no map")
	assert.Equal(t, []string{"Singapore"}, empty.Unmapped)
	assert.Empty(t, buildCountryMap(nil, embeddedMapCodes(), nil).JSON)
}

// mapOption is the decoded ECharts option of the downloads map, with the series of the
// countries and of the cities
type mapOption struct {
	VisualMap *echartsPiecewiseMap `json:"visualMap"`
	Geo       echartsGeo           `json:"geo"`
	Series    []json.RawMessage    `json:"series"`
}

// decodeMap decodes a map option, with its cities series when it has one
func decodeMap(t *testing.T, js template.JS) (opt mapOption, countries echartsMapSeries, cities *echartsCitySeries) {
	t.Helper()
	require.NoError(t, json.Unmarshal([]byte(js), &opt))
	require.NotEmpty(t, opt.Series)
	require.NoError(t, json.Unmarshal(opt.Series[0], &countries))
	assert.Equal(t, "map", countries.Type)
	if len(opt.Series) > 1 {
		require.Len(t, opt.Series, 2)
		cities = &echartsCitySeries{}
		require.NoError(t, json.Unmarshal(opt.Series[1], cities))
	}
	return opt, countries, cities
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int]string{1: "1", 999: "999", 1000: "1,000", 99999: "99,999", 1234567: "1,234,567"} {
		assert.Equal(t, want, groupDigits(n))
	}
}

func TestServerDashboardCountryMap(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	minute := time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
	countries := map[string]int{"DE": 2, "SG": 1}
	// more countries than the table lists; the table takes Germany and the first 19 of these
	for code := range strings.FieldsSeq("AT BE BG CH CZ DK EE ES FI FR GR HR HU IE IT LT LV NL NO PL PT RO") {
		countries[code] = 1
	}
	require.NoError(t, engine.Save(store.Candle{StartMinute: minute,
		Nodes: map[string]store.Info{store.AllNode: {Volume: 3, Countries: countries}}}))
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}}).routes())
	defer ts.Close()
	get := func(path string) string {
		resp, err := http.Get(ts.URL + path) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return string(b)
	}
	body := get("/fragment/dashboard?period=1h")
	assert.Contains(t, body, `<div id="countries-map" class="chart-container" data-map="world" data-map-url="/static/world.json">`,
		"no data-echarts on the map, so a charts.js without map support skips it")
	assert.Contains(t, get("/static/charts.js"), `querySelectorAll("[data-echarts], [data-map]")`,
		"so the charts.js that draws the map selects its container")
	assert.Contains(t, body, "Not on the map: Singapore.")
	assert.Contains(t, body, `{"name":"Germany","value":2}`)
	assert.Contains(t, body, `{"name":"Brazil","value":0}`)
	assert.Contains(t, body, `{"name":"Romania","value":1}`, "a country below the table's top 20 is on the map")
	assert.NotContains(t, body, "<td>Romania", "and not in the table")
	assert.Equal(t, 20, strings.Count(body, "<td><div class=\"bar-fill\""), "the table keeps its top 20")

	other, err := store.NewBolt(filepath.Join(t.TempDir(), "other.bd"))
	require.NoError(t, err)
	require.NoError(t, other.Save(store.Candle{StartMinute: minute,
		Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Countries: map[string]int{"SG": 1}}}}))
	ts2 := httptest.NewServer((&Server{Engine: other, Aggregator: &store.Aggregator{}}).routes())
	defer ts2.Close()
	resp, err := http.Get(ts2.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.NotContains(t, string(b), "countries-map", "no country on the map, no map")
	assert.Contains(t, string(b), "<small> Not on the map: Singapore.</small>", "and the note says why")

	geo := get("/static/world.json")
	assert.True(t, strings.HasPrefix(geo, `{"type":"FeatureCollection"`), "the map file is served")
}

func TestServerCountryMapOverride(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	require.NoError(t, engine.Save(store.Candle{StartMinute: time.Now().Add(-10 * time.Minute).Truncate(time.Minute),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Countries: map[string]int{"SG": 1}}}}))
	page := func(t *testing.T, geometry string) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "static"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "static", worldMapFile), []byte(`{"type":"FeatureCollection","features":[`+
			`{"type":"Feature","properties":{"name":"SG"},"geometry":`+geometry+`}]}`), 0o600))
		ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, WebappDir: dir}).routes())
		defer ts.Close()
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return string(b)
	}
	body := page(t, `{"type":"Polygon","coordinates":[[[103.6,1.2],[104,1.2],[104,1.5],[103.6,1.2]]]}`)
	assert.Contains(t, body, `{"name":"Singapore","value":1}`, "the map the page is served has Singapore")
	assert.NotContains(t, body, "Not on the map")

	body = page(t, `{"type":"Point","coordinates":[103.8,1.35]}`)
	assert.NotContains(t, body, "countries-map", "a point has no area to shade")
	assert.Contains(t, body, "Not on the map: Singapore.")
	for _, empty := range []string{`[]`, `[ ]`, `[[]]`, `[[[ ]]]`, `null`} {
		body = page(t, `{"type":"MultiPolygon","coordinates":`+empty+`}`)
		assert.Contains(t, body, "Not on the map: Singapore.", "nor does an empty shape: %s", empty)
	}
}

func TestReadMapCodesLogsFailure(t *testing.T) {
	var logged bytes.Buffer
	lgr.Setup(lgr.Out(&logged), lgr.Err(&logged))
	defer lgr.Setup()

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, worldMapFile), 0o750)) // opens, but can't be read
	assert.Empty(t, readMapCodes(os.DirFS(dir)))
	assert.Contains(t, logged.String(), "WARN  can't read map world.json")

	logged.Reset()
	dir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, worldMapFile), []byte(`{"features":`), 0o600))
	assert.Empty(t, readMapCodes(os.DirFS(dir)))
	assert.Contains(t, logged.String(), "WARN  can't parse map world.json")

	logged.Reset()
	assert.NotEmpty(t, readMapCodes((&Server{}).staticAssets()))
	assert.NotContains(t, logged.String(), "WARN", "the embedded map reads without a warning")
}
