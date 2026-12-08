package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/rlb-stats/app/store"
)

// placesStub is a PlaceSource of fixed places, which records the period it was asked for
type placesStub struct {
	places   []store.Place
	err      error
	from, to time.Time
	calls    int
}

func (p *placesStub) CountedPlaces(_ context.Context, from, to time.Time, fn func(store.Place) error) error {
	p.from, p.to = from, to
	p.calls++
	for _, pl := range p.places {
		if err := fn(pl); err != nil {
			return err
		}
	}
	return p.err
}

func TestComputeCities(t *testing.T) {
	berlinA, berlinB := [2]float64{52.52, 13.4}, [2]float64{52.5, 13.3}
	src := &placesStub{places: []store.Place{
		{Country: "DE", City: "Berlin", LatLon: &berlinA},
		{Country: "DE", City: "Berlin", LatLon: &berlinB},
		{Country: "DE", City: "Berlin", LatLon: &berlinB},
		{Country: "DE", City: "Berlin"}, // stored before coordinates: counts, places no point
		{Country: "US", City: "Portland", LatLon: &[2]float64{45.52, -122.68}},
		{Country: "AU", City: "Portland", LatLon: &[2]float64{-38.34, 141.6}},
		{Country: "AU", City: "Portland", LatLon: &[2]float64{-38.34, 141.6}},
		{Country: "LV", City: "Riga"}, // no coordinates at all: a row, no point
		{Country: "LV", City: "Riga"},
		{Country: "NL"}, // no city
	}}
	from, to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	got, err := computeCities(context.Background(), src, from, to)
	require.NoError(t, err)
	assert.Equal(t, from, src.from)
	assert.Equal(t, to, src.to)
	assert.Equal(t, 9, got.Located)
	assert.Equal(t, []CityStats{
		{Name: "Berlin, Germany", Count: 4, Percent: 100},
		{Name: "Portland, Australia", Count: 2, Percent: 50},
		{Name: "Riga, Latvia", Count: 2, Percent: 50},
		{Name: "Portland, United States", Count: 1, Percent: 25},
	}, got.Rows, "a city is its name with its country; ties go by name")
	assert.Equal(t, []cityPoint{
		{Name: "Berlin", Country: "DE", LatLon: berlinB, Count: 4},
		{Name: "Portland", Country: "AU", LatLon: [2]float64{-38.34, 141.6}, Count: 2},
		{Name: "Portland", Country: "US", LatLon: [2]float64{45.52, -122.68}, Count: 1},
	}, got.points, "a point where most of the city's downloads were located, none without coordinates")

	src.err = errors.New("boom")
	_, err = computeCities(context.Background(), src, from, to)
	require.Error(t, err)
}

func TestComputeCitiesLimits(t *testing.T) {
	src := &placesStub{}
	for i := range cityMapPoints + 10 {
		for range i + 1 { // city i has i+1 downloads, so the busiest come last
			src.places = append(src.places, store.Place{Country: "DE", City: fmt.Sprintf("c%04d", i), LatLon: &[2]float64{float64(i) / 100, 0}})
		}
	}
	got, err := computeCities(context.Background(), src, time.Time{}, time.Now())
	require.NoError(t, err)
	require.Len(t, got.Rows, cityTopRows)
	assert.Equal(t, fmt.Sprintf("c%04d, Germany", cityMapPoints+9), got.Rows[0].Name)
	require.Len(t, got.points, cityMapPoints, "the map draws the busiest cities only")
	assert.Equal(t, cityMapPoints+10, got.points[0].Count)
	assert.Equal(t, 11, got.points[len(got.points)-1].Count)
}

func TestBusiest(t *testing.T) {
	_, ok := busiest(nil)
	assert.False(t, ok)
	ll, ok := busiest(map[[2]float64]int{{1, 5}: 2, {1, 4}: 2, {2, 0}: 2, {9, 9}: 1})
	require.True(t, ok)
	assert.Equal(t, [2]float64{1, 4}, ll, "a tie goes to the southernmost, then the westernmost")
}

func TestPointSize(t *testing.T) {
	assert.InDelta(t, 16.0, pointSize(100, 100), 0)
	assert.InDelta(t, 10.0, pointSize(25, 100), 0, "by area")
	assert.InDelta(t, 4.0, pointSize(0, 100), 0)
	assert.InDelta(t, 4.0, pointSize(1, 0), 0)
}

func TestCitiesTTL(t *testing.T) {
	assert.Equal(t, shortCitiesTTL, citiesTTL(time.Hour))
	assert.Equal(t, shortCitiesTTL, citiesTTL(24*time.Hour))
	assert.Equal(t, longCitiesTTL, citiesTTL(10*24*time.Hour))
	assert.Equal(t, longCitiesTTL, citiesTTL(0), "the whole history")
}

func TestBuildCountryMapCities(t *testing.T) {
	cities := []cityPoint{
		{Name: "Moscow", Country: "RU", LatLon: [2]float64{55.75, 37.62}, Count: 100},
		{Name: "Singapore", Country: "SG", LatLon: [2]float64{1.29, 103.85}, Count: 25},
	}
	m := buildCountryMap([]CountryStats{
		{Code: "RU", Name: "Russia", Count: 100},
		{Code: "SG", Name: "Singapore", Count: 25},
		{Code: "MT", Name: "Malta", Count: 1},
	}, embeddedMapCodes(), cities)
	assert.Equal(t, []string{"Malta"}, m.Unmapped, "a country with a city's point is on the map")
	opt, countries, points := decodeMap(t, m.JSON)
	require.NotNil(t, opt.VisualMap)
	assert.Contains(t, string(m.JSON), `"seriesIndex":0`, "the bands shade the countries, not the points")
	assert.Equal(t, 0, countries.GeoIndex)
	require.NotNil(t, points)
	assert.Equal(t, "scatter", points.Type)
	assert.Equal(t, "geo", points.CoordinateSystem)
	assert.Equal(t, "{b}", points.Tooltip.Formatter)
	assert.Equal(t, []echartsCityItem{
		{Name: "Moscow: 100", Value: [3]float64{37.62, 55.75, 100}, SymbolSize: 16},
		{Name: "Singapore: 25", Value: [3]float64{103.85, 1.29, 25}, SymbolSize: 10},
	}, points.Data, "longitude first, as ECharts reads coordinates")

	only := buildCountryMap([]CountryStats{{Code: "SG", Name: "Singapore", Count: 25}}, embeddedMapCodes(), cities[1:])
	assert.Empty(t, only.Unmapped)
	opt, countries, points = decodeMap(t, only.JSON)
	assert.Nil(t, opt.VisualMap, "no country on the map has downloads, so no bands")
	assert.Len(t, countries.Data, len(embeddedMapCodes()), "every country still has an item, so none shows NaN")
	require.NotNil(t, points, "the point is drawn")
	assert.Len(t, points.Data, 1)

	_, _, points = decodeMap(t, buildCountryMap([]CountryStats{{Code: "RU", Name: "Russia", Count: 1}}, embeddedMapCodes(), nil).JSON)
	assert.Nil(t, points, "no cities, no points series")
	noMap := buildCountryMap([]CountryStats{{Code: "SG", Name: "Singapore", Count: 25}}, nil, cities)
	assert.Empty(t, noMap.JSON, "no map file, no map")
	assert.Equal(t, []string{"Singapore"}, noMap.Unmapped, "and the note still names the country")
}

func TestServerDashboardCities(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	minute := now.Add(-10 * time.Minute)
	sg := &[2]float64{1.29, 103.85}
	require.NoError(t, engine.SaveBatch(store.Batch{
		Candles: []store.Candle{{StartMinute: minute, Nodes: map[string]store.Info{
			store.AllNode: {Volume: 4, Countries: map[string]int{"SG": 2, "DE": 2}},
			"n1":          {Volume: 4},
			"n2":          {Volume: 0},
		}}},
		Records: []store.Record{
			{End: minute, Listener: "a", File: "/e.mp3", Counted: true, Country: "SG", City: "Singapore", LatLon: sg},
			{End: minute, Listener: "b", File: "/e.mp3", Counted: true, Country: "SG", City: "Singapore", LatLon: sg},
			{End: minute, Listener: "c", File: "/e.mp3", Counted: true, Country: "DE", City: "<b>Berlin</b>"},
			{End: minute, Listener: "d", File: "/e.mp3", Counted: true, Country: "DE"},
		},
	}))
	clock := now
	srv := &Server{Engine: engine, Aggregator: &store.Aggregator{}, Places: engine, now: func() time.Time { return clock }}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(ts.URL + path) //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return string(b)
	}

	body := get("/fragment/dashboard?period=1h")
	assert.Contains(t, body, "<h2>Top Cities</h2>")
	assert.Contains(t, body, "<small>3 of the period's 4 downloads have a city in their request record",
		"a period up to a day has no read time")
	assert.Contains(t, body, "<td>Singapore, Singapore</td>")
	assert.Contains(t, body, "<td>&lt;b&gt;Berlin&lt;/b&gt;, Germany</td>", "names are escaped")
	assert.Contains(t, body, `"name":"Singapore: 2","value":[103.85,1.29,2]`, "the point is on the map")
	assert.NotContains(t, body, "Not on the map", "Singapore has a point")

	require.NoError(t, engine.SaveBatch(store.Batch{Records: []store.Record{
		{End: minute.Add(time.Minute), Listener: "e", File: "/e.mp3", Counted: true, Country: "DE", City: "Hamburg"},
	}}))
	clock = now.Add(shortCitiesTTL - time.Second)
	assert.NotContains(t, get("/fragment/dashboard?period=1h"), "Hamburg", "reused within the TTL")
	clock = now.Add(shortCitiesTTL)
	assert.Contains(t, get("/fragment/dashboard?period=1h"), "<td>Hamburg, Germany</td>", "read again after it")

	clock = now
	body = get("/fragment/dashboard?period=30d")
	readAt := now.UTC().Format("15:04") // the dashboard's zone, UTC without one set
	assert.Contains(t, body, "<small>Read at "+readAt+": 4 of the period's 4 downloads by then have a city",
		"a longer period, reused for longer, says when it was read")

	body = get("/fragment/dashboard?period=1h&node=n1")
	assert.NotContains(t, body, "Top Cities", "a node's view leaves the aggregate's cities out")
	assert.Contains(t, body, "Top files, countries, cities and apps are counted across all nodes")

	noPlaces := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, now: func() time.Time { return now }}).routes())
	defer noPlaces.Close()
	resp, err := http.Get(noPlaces.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.NotContains(t, string(b), "Top Cities", "no records, no cities")
	assert.Contains(t, string(b), "Not on the map: Singapore.", "and no points")
	assert.False(t, strings.Contains(string(b), `"scatter"`))
}

func TestServerDashboardCitiesWholeMinutes(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Date(2026, 12, 7, 12, 0, 30, 0, time.UTC)
	first := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC) // the minute the 1h period starts in, at 11:00:30
	require.NoError(t, engine.SaveBatch(store.Batch{
		Candles: []store.Candle{
			{StartMinute: first, Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Countries: map[string]int{"DE": 1}}}},
			{StartMinute: first.Add(time.Minute), Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Countries: map[string]int{"DE": 1}}}},
		},
		Records: []store.Record{
			{End: first.Add(45 * time.Second), Listener: "a", File: "/e.mp3", Counted: true, Country: "DE", City: "Hamburg"},
			{End: first.Add(time.Minute), Listener: "b", File: "/e.mp3", Counted: true, Country: "DE", City: "Berlin"},
		},
	}))
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, Places: engine,
		now: func() time.Time { return now }}).routes())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
	require.NoError(t, err)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	body := string(b)
	assert.Contains(t, body, "1 of the period's 1 downloads have a city", "the records cover the minutes the total counts")
	assert.Contains(t, body, "<td>Berlin, Germany</td>")
	assert.NotContains(t, body, "Hamburg", "a record in the minute the total leaves out")
}

func TestServerDashboardCitiesError(t *testing.T) {
	engine, err := store.NewBolt(filepath.Join(t.TempDir(), "stats.bd"))
	require.NoError(t, err)
	defer engine.Close()
	now := time.Now()
	require.NoError(t, engine.Save(store.Candle{StartMinute: now.Add(-10 * time.Minute).Truncate(time.Minute),
		Nodes: map[string]store.Info{store.AllNode: {Volume: 1, Countries: map[string]int{"DE": 1}}}}))
	src := &placesStub{places: []store.Place{{Country: "DE", City: "Berlin"}}, err: errors.New("boom")}
	ts := httptest.NewServer((&Server{Engine: engine, Aggregator: &store.Aggregator{}, Places: src}).routes())
	defer ts.Close()
	for range 2 {
		resp, err := http.Get(ts.URL + "/fragment/dashboard?period=1h") //nolint:gosec,noctx // test server url
		require.NoError(t, err)
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode, "the dashboard still renders")
		assert.NotContains(t, string(b), "Top Cities")
		assert.Contains(t, string(b), "<td>Germany")
	}
	assert.Equal(t, 2, src.calls, "a failed read is not kept")
}
