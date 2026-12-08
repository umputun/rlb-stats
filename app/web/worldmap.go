package web

import (
	"encoding/json"
	"html/template"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	log "github.com/go-pkgz/lgr"
)

// worldMapFile is the map the Top Countries section draws, under static/: Natural Earth's
// 1:110m countries (public domain), one feature per ISO 3166-1 alpha-2 code in its "name"
// property, simplified to a tenth of a degree
const worldMapFile = "world.json"

// mapCodes lists the country codes the map the page is served has a shape for, read once
// from the same files the static route serves, so a --webapp copy of the map counts
func (s *Server) mapCodes() map[string]bool {
	s.mapOnce.Do(func() { s.mapCodeSet = readMapCodes(s.staticAssets()) })
	return s.mapCodeSet
}

// readMapCodes reads the codes of the map file's features in fsys that have an area to shade,
// a polygon or several; an unreadable file has none and is logged
func readMapCodes(fsys fs.FS) map[string]bool {
	codes := map[string]bool{}
	b, err := fs.ReadFile(fsys, worldMapFile)
	if err != nil {
		log.Printf("[WARN] can't read map %s, the dashboard leaves the map out, %s", worldMapFile, err)
		return codes
	}
	var geo struct {
		Features []struct {
			Properties struct {
				Name string `json:"name"`
			} `json:"properties"`
			Geometry struct {
				Type        string `json:"type"`
				Coordinates any    `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(b, &geo); err != nil {
		log.Printf("[WARN] can't parse map %s, the dashboard leaves the map out, %s", worldMapFile, err)
		return codes
	}
	for _, f := range geo.Features {
		g := f.Geometry
		if (g.Type == "Polygon" || g.Type == "MultiPolygon") && hasPosition(g.Coordinates) {
			codes[f.Properties.Name] = true
		}
	}
	return codes
}

// hasPosition reports whether decoded GeoJSON coordinates hold at least one position, a list
// of numbers, at any depth; an empty shape such as [], [[]] or null has none
func hasPosition(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	if _, isNumber := list[0].(float64); isNumber {
		return true
	}
	return slices.ContainsFunc(list, hasPosition)
}

// CountryMap is the downloads map of the Top Countries section
type CountryMap struct {
	JSON     template.JS // ECharts option; empty when no country on the map has downloads
	Unmapped []string    // names of countries with downloads that the map has no shape of their own for
}

// echartsMapOption is the ECharts option for the downloads map: countries shaded by
// downloads in decade bands on a geo component, with a point for each city on it
type echartsMapOption struct {
	Tooltip   echartsMapTooltip    `json:"tooltip"`
	VisualMap *echartsPiecewiseMap `json:"visualMap,omitempty"`
	Geo       echartsGeo           `json:"geo"`
	Series    []any                `json:"series"`
}

type echartsMapTooltip struct {
	Trigger   string `json:"trigger,omitempty"`
	Formatter string `json:"formatter"`
}

type echartsPiecewiseMap struct {
	Type        string         `json:"type"`
	SeriesIndex int            `json:"seriesIndex"` // the series the bands colour: the countries on the map, beside the points
	Pieces      []echartsPiece `json:"pieces"`
	Left        string         `json:"left,omitempty"`
	Right       string         `json:"right,omitempty"`
	Top         string         `json:"top,omitempty"`
	Bottom      string         `json:"bottom,omitempty"`
}

type echartsPiece struct {
	Min   int    `json:"min"`
	Max   int    `json:"max"`
	Label string `json:"label"`
}

type echartsGeo struct {
	Map     string            `json:"map"`
	NameMap map[string]string `json:"nameMap"` // country code to name, so tooltips and data use names
}

type echartsMapSeries struct {
	Type     string            `json:"type"`
	GeoIndex int               `json:"geoIndex"` // shades the regions of the geo component
	Tooltip  echartsMapTooltip `json:"tooltip"`
	Data     []echartsMapItem  `json:"data"`
}

type echartsMapItem struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

type echartsCitySeries struct {
	Type             string            `json:"type"`
	CoordinateSystem string            `json:"coordinateSystem"`
	Tooltip          echartsMapTooltip `json:"tooltip"`
	Data             []echartsCityItem `json:"data"`
}

type echartsCityItem struct {
	Name       string     `json:"name"`
	Value      [3]float64 `json:"value"` // longitude, latitude, downloads
	SymbolSize float64    `json:"symbolSize"`
}

// buildCountryMap shades each country on the map, one with a code in codes, by its downloads,
// and draws a point for each of the cities. The bands are decades, 1-9, 10-99 and so on up to
// the busiest country, since downloads per country span several orders of magnitude and a
// linear scale would leave all but the top few the same colour. A country the map has no
// shape for is listed as not on the map unless one of its cities has a point.
func buildCountryMap(countries []CountryStats, codes map[string]bool, cities []cityPoint) CountryMap {
	var res CountryMap
	pointed := map[string]bool{} // countries with a point, when the map is drawn
	if len(codes) > 0 {
		for _, c := range cities {
			pointed[c.Country] = true
		}
	}
	maxCount := 0
	data := []echartsMapItem{}
	for _, c := range countries {
		if c.Count <= 0 {
			continue
		}
		if !codes[c.Code] {
			if c.Name != c.Code && !pointed[c.Code] { // a code with no name is not a country to point out
				res.Unmapped = append(res.Unmapped, c.Name)
			}
			continue
		}
		data = append(data, echartsMapItem{Name: c.Name, Value: c.Count})
		maxCount = max(maxCount, c.Count)
	}
	slices.Sort(res.Unmapped)
	if (len(data) == 0 && len(cities) == 0) || len(codes) == 0 {
		return res
	}
	// a country without an item shows NaN in the tooltip, so each one on the map without
	// downloads gets a zero, which the bands leave out
	seen := make(map[string]bool, len(data))
	for _, d := range data {
		seen[d.Name] = true
	}
	for code := range codes {
		if name := countryName(code); !seen[name] {
			data = append(data, echartsMapItem{Name: name})
		}
	}
	slices.SortFunc(data, func(a, b echartsMapItem) int { return strings.Compare(a.Name, b.Name) })
	nameMap := make(map[string]string, len(codes))
	for code := range codes {
		nameMap[code] = countryName(code)
	}
	opt := echartsMapOption{
		Tooltip: echartsMapTooltip{Trigger: "item", Formatter: "{b}: {c}"},
		Geo:     echartsGeo{Map: "world", NameMap: nameMap},
		Series:  []any{echartsMapSeries{Type: "map", Tooltip: echartsMapTooltip{Formatter: "{b}: {c}"}, Data: data}},
	}
	if maxCount > 0 {
		var pieces []echartsPiece
		for lo := 1; lo <= maxCount; lo *= 10 {
			pieces = append(pieces, echartsPiece{Min: lo, Max: lo*10 - 1, Label: groupDigits(lo) + "–" + groupDigits(lo*10-1)})
		}
		opt.VisualMap = &echartsPiecewiseMap{Type: "piecewise", Pieces: pieces, Left: "left", Bottom: "bottom"}
	}
	if len(cities) > 0 {
		items := make([]echartsCityItem, len(cities))
		for i, c := range cities {
			// the name carries the count, as a tooltip template has no placeholder for one value of three
			items[i] = echartsCityItem{Name: c.Name + ": " + strconv.Itoa(c.Count), Value: [3]float64{c.LatLon[1], c.LatLon[0], float64(c.Count)},
				SymbolSize: pointSize(c.Count, cities[0].Count)}
		}
		opt.Series = append(opt.Series, echartsCitySeries{Type: "scatter", CoordinateSystem: "geo",
			Tooltip: echartsMapTooltip{Formatter: "{b}"}, Data: items})
	}
	b, err := json.Marshal(opt)
	if err != nil {
		return CountryMap{}
	}
	res.JSON = template.JS(b) //nolint:gosec // trusted server-generated JSON
	return res
}

// groupDigits writes n with a comma between groups of three digits
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
