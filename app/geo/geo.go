// Package geo finds the country and city of a client IP in a MaxMind DB file, the format of
// MaxMind GeoLite2 and DB-IP Lite, in their country and city editions
package geo

import (
	"fmt"
	"math"
	"net/netip"
	"strings"

	"github.com/oschwald/maxminddb-golang/v2"
)

// Location is where an IP address is, as far as the database knows: an ISO 3166-1 alpha-2
// country code and the English city name, each empty when unknown, and the city's latitude
// and longitude, nil without a city
type Location struct {
	Country string
	City    string
	LatLon  *[2]float64
}

// DB looks up locations in one database file, mapped into memory at Open and read on every
// Lookup until Close, so the file must be replaced by renaming, never rewritten in place
type DB struct {
	reader *maxminddb.Reader
}

// record is the part of a GeoLite2 or DB-IP Lite record that Lookup reads; a country edition
// has no city
type record struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	City struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"city"`
	Location struct {
		Latitude  *float64 `maxminddb:"latitude"`
		Longitude *float64 `maxminddb:"longitude"`
	} `maxminddb:"location"`
}

// Open maps the database at path. It refuses a database without countries, such as an
// ASN edition, which would open and then locate nothing.
func Open(path string) (*DB, error) {
	r, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	if t := r.Metadata.DatabaseType; !strings.Contains(t, "Country") && !strings.Contains(t, "City") {
		_ = r.Close()
		return nil, fmt.Errorf("%s is a %q database, not a country or city one", path, t)
	}
	return &DB{reader: r}, nil
}

// Lookup returns the location of ip. An address that does not parse, or that the database
// does not cover, such as a private one, has an empty location. Coordinates are kept only
// with a city, since a database that knows only the country gives the country's centre, and
// only within the globe's range, which also leaves out NaN and infinity that a malformed
// file can hold and the record could not be saved with. They are rounded to two decimal
// places, about a kilometre.
func (d *DB) Lookup(ip string) Location {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return Location{}
	}
	var rec record
	if err := d.reader.Lookup(addr.Unmap()).Decode(&rec); err != nil {
		return Location{}
	}
	loc := Location{Country: rec.Country.ISOCode, City: rec.City.Names.En}
	lat, lon := rec.Location.Latitude, rec.Location.Longitude
	if loc.City != "" && lat != nil && lon != nil && *lat >= -90 && *lat <= 90 && *lon >= -180 && *lon <= 180 {
		loc.LatLon = &[2]float64{round2(*lat), round2(*lon)}
	}
	return loc
}

// round2 rounds a coordinate to two decimal places
func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// Credit is the attribution a database's licence asks for where its results are shown:
// Text, then Link pointing at URL. It is empty for a database whose terms are not known.
type Credit struct {
	Text string
	Link string
	URL  string
}

// Credit returns the attribution for the open database, by its vendor
func (d *DB) Credit() Credit {
	return creditFor(d.reader.Metadata.DatabaseType)
}

// creditFor names the attribution DB-IP Lite and GeoLite2 databases require, by the
// database type their files carry ("DBIP-City-Lite", "GeoLite2-Country")
func creditFor(dbType string) Credit {
	switch {
	case strings.HasPrefix(dbType, "DBIP"):
		return Credit{Text: "IP geolocation by", Link: "DB-IP", URL: "https://db-ip.com"}
	case strings.HasPrefix(dbType, "GeoLite2"):
		return Credit{Text: "This product includes GeoLite2 data created by MaxMind, available from",
			Link: "https://www.maxmind.com", URL: "https://www.maxmind.com"}
	}
	return Credit{}
}

// Close releases the database file
func (d *DB) Close() error {
	return d.reader.Close()
}
