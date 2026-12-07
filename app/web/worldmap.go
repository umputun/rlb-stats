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
	for _, item := range list {
		if hasPosition(item) {
			return true
		}
	}
	return false
}

// CountryMap is the downloads map of the Top Countries section
type CountryMap struct {
	JSON     template.JS // ECharts option; empty when no country on the map has downloads
	Unmapped []string    // names of countries with downloads that the map has no shape of their own for
}

// echartsMapOption is the ECharts option for the downloads map: countries shaded by
// downloads in decade bands
type echartsMapOption struct {
	Tooltip   echartsMapTooltip   `json:"tooltip"`
	VisualMap echartsPiecewiseMap `json:"visualMap"`
	Series    []echartsMapSeries  `json:"series"`
}

type echartsMapTooltip struct {
	Trigger   string `json:"trigger"`
	Formatter string `json:"formatter"`
}

type echartsPiecewiseMap struct {
	Type   string         `json:"type"`
	Pieces []echartsPiece `json:"pieces"`
	Left   string         `json:"left"`
	Bottom string         `json:"bottom"`
}

type echartsPiece struct {
	Min   int    `json:"min"`
	Max   int    `json:"max"`
	Label string `json:"label"`
}

type echartsMapSeries struct {
	Type    string            `json:"type"`
	Map     string            `json:"map"`
	NameMap map[string]string `json:"nameMap"` // country code to name, so tooltips and data use names
	Data    []echartsMapItem  `json:"data"`
}

type echartsMapItem struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

// buildCountryMap shades each country on the map, one with a code in codes, by its downloads. The bands are decades,
// 1-9, 10-99 and so on up to the busiest country, since downloads per country span several
// orders of magnitude and a linear scale would leave all but the top few the same colour.
func buildCountryMap(countries []CountryStats, codes map[string]bool) CountryMap {
	var res CountryMap
	maxCount := 0
	data := []echartsMapItem{}
	for _, c := range countries {
		if c.Count <= 0 {
			continue
		}
		if !codes[c.Code] {
			if c.Name != c.Code { // a code with no name is not a country to point out
				res.Unmapped = append(res.Unmapped, c.Name)
			}
			continue
		}
		data = append(data, echartsMapItem{Name: c.Name, Value: c.Count})
		maxCount = max(maxCount, c.Count)
	}
	slices.Sort(res.Unmapped)
	if len(data) == 0 {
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
	var pieces []echartsPiece
	for lo := 1; lo <= maxCount; lo *= 10 {
		pieces = append(pieces, echartsPiece{Min: lo, Max: lo*10 - 1, Label: groupDigits(lo) + "–" + groupDigits(lo*10-1)})
	}
	nameMap := make(map[string]string, len(codes))
	for code := range codes {
		nameMap[code] = countryName(code)
	}
	opt := echartsMapOption{
		Tooltip:   echartsMapTooltip{Trigger: "item", Formatter: "{b}: {c}"},
		VisualMap: echartsPiecewiseMap{Type: "piecewise", Pieces: pieces, Left: "left", Bottom: "bottom"},
		Series:    []echartsMapSeries{{Type: "map", Map: "world", NameMap: nameMap, Data: data}},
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
