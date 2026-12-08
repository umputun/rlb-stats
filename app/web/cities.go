package web

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/rlb-stats/app/store"
)

// PlaceSource reads where counted downloads came from, as store.Bolt does: the place of each
// counted download with a city in a period, oldest first
type PlaceSource interface {
	CountedPlaces(ctx context.Context, from, to time.Time, fn func(store.Place) error) error
}

const (
	cityTopRows    = 20               // cities the Top Cities table lists
	cityMapPoints  = 300              // cities the map draws a point for, the busiest
	citiesTimeout  = time.Minute      // bounds one read of a period's records
	shortCitiesTTL = time.Minute      // reuse of the figures of a period up to a day
	longCitiesTTL  = 10 * time.Minute // and of a longer one, which reads more records
)

// CityData is the Top Cities section of a period
type CityData struct {
	Total   int    // the period's downloads in the minute counts when the records were read
	Located int    // counted downloads in the period whose record has a city
	ReadAt  string // when the records were read, in the server's time zone; empty for a period up to a day
	Rows    []CityStats
	points  []cityPoint // cities with coordinates, the most downloads first, up to cityMapPoints
}

// CityStats is one row of Top Cities
type CityStats struct {
	Name    string // city, then country
	Count   int
	Percent int // 0-100, relative to the top city
}

// cityPoint is a city drawn on the map
type cityPoint struct {
	Name    string
	Country string // code
	LatLon  [2]float64
	Count   int
}

// citiesTTL is how long the cities of a period are reused: a minute for a period up to a
// day, which reads few records and moves fast, and ten minutes for a longer one
func citiesTTL(period time.Duration) time.Duration {
	if period > 0 && period <= 24*time.Hour {
		return shortCitiesTTL
	}
	return longCitiesTTL
}

// computeCities counts the counted downloads of [from, to) by city. A city is its name with
// its country, so towns of one name in two countries stay apart. Its point goes where most of
// its downloads were located, as one city can have several coordinates in the database;
// records stored without coordinates count in the table and draw no point.
func computeCities(ctx context.Context, src PlaceSource, from, to time.Time) (*CityData, error) {
	type city struct{ name, country string }
	counts := map[city]int{}
	coords := map[city]map[[2]float64]int{}
	res := &CityData{}
	err := src.CountedPlaces(ctx, from, to, func(p store.Place) error {
		if p.City == "" || p.Country == "" {
			return nil
		}
		c := city{p.City, p.Country}
		counts[c]++
		res.Located++
		if p.LatLon != nil {
			if coords[c] == nil {
				coords[c] = map[[2]float64]int{}
			}
			coords[c][*p.LatLon]++
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the period's records: %w", err)
	}

	cities := make([]city, 0, len(counts))
	for c := range counts {
		cities = append(cities, c)
	}
	name := func(c city) string { return c.name + ", " + countryName(c.country) }
	slices.SortFunc(cities, func(a, b city) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(name(a), name(b)), cmp.Compare(a.country, b.country))
	})

	for _, c := range cities[:min(cityTopRows, len(cities))] {
		res.Rows = append(res.Rows, CityStats{Name: name(c), Count: counts[c], Percent: counts[c] * 100 / counts[cities[0]]})
	}
	for _, c := range cities {
		if len(res.points) == cityMapPoints {
			break
		}
		if ll, ok := busiest(coords[c]); ok {
			res.points = append(res.points, cityPoint{Name: c.name, Country: c.country, LatLon: ll, Count: counts[c]})
		}
	}
	return res, nil
}

// busiest returns the coordinates with the most downloads, the southernmost and then the
// westernmost of a tie, so the choice does not depend on map order
func busiest(coords map[[2]float64]int) ([2]float64, bool) {
	var best [2]float64
	bestCount := 0
	for ll, n := range coords {
		if n > bestCount || n == bestCount && (ll[0] < best[0] || ll[0] == best[0] && ll[1] < best[1]) {
			best, bestCount = ll, n
		}
	}
	return best, bestCount > 0
}

// pointSize is the diameter in pixels of a city's point: 4 for the fewest downloads up to 16
// for the busiest city, by area
func pointSize(count, maxCount int) float64 {
	if maxCount <= 0 {
		return 4
	}
	return math.Round(4 + 12*math.Sqrt(float64(count)/float64(maxCount)))
}

// topCities returns the cities of the period from from to now, read through the cache, or nil
// when the records cannot be read. The read does not stop when the request that started it goes away, since other
// requests may be waiting for it.
func (s *Server) topCities(ctx context.Context, period string, dur time.Duration, from, now time.Time, total int) *CityData {
	ttl := citiesTTL(dur)
	data, err := s.cities.get(period, now, ttl, func() (*CityData, error) {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), citiesTimeout)
		defer cancel()
		d, err := computeCities(cctx, s.Places, from, now)
		if d != nil {
			// the figures are kept for a while, so they are compared with the total they were read with
			d.Total = total
			if ttl > shortCitiesTTL {
				d.ReadAt = now.In(time.Local).Format("15:04")
			}
		}
		return d, err
	})
	if err != nil {
		log.Printf("[WARN] can't read the cities of period %s, %s", period, err)
		return nil
	}
	return data
}
