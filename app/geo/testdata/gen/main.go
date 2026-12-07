// Command gen writes the databases the geo tests read: test.mmdb, a few documentation
// networks (RFC 5737, RFC 3849) with made-up locations in the GeoLite2 City layout, one
// of them with a country and its centre but no city, one with a city and no coordinates,
// one with a city and coordinates off the globe, and asn.mmdb, an ASN edition Open must refuse. It
// lives under testdata, out of the main module, so its writer library is not a dependency
// of rlb-stats. Run it from this directory:
//
//	go run . ../test.mmdb ../asn.mmdb
package main

import (
	"log"
	"math"
	"net"
	"os"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: gen <city.mmdb> <asn.mmdb>")
	}
	writeCity(os.Args[1])
	writeASN(os.Args[2])
}

func writeCity(path string) {
	w, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoLite2-City", RecordSize: 24,
		IncludeReservedNetworks: true, Description: map[string]string{"en": "rlb-stats test data"}})
	if err != nil {
		log.Fatal(err)
	}
	// place is a record with a country, a city unless empty, and a location when latLon is given
	place := func(country, city string, latLon ...float64) mmdbtype.Map {
		m := mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String(country),
			"names": mmdbtype.Map{"en": mmdbtype.String(country)}}}
		if city != "" {
			m["city"] = mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String(city)}}
		}
		if len(latLon) == 2 {
			m["location"] = mmdbtype.Map{"latitude": mmdbtype.Float64(latLon[0]), "longitude": mmdbtype.Float64(latLon[1])}
		}
		return m
	}
	for cidr, data := range map[string]mmdbtype.Map{
		"192.0.2.0/24":     place("GB", "London", 51.5142, -0.0931),
		"198.51.100.0/24":  place("DE", "", 51.2993, 9.491), // a country's centre, as GeoLite2 gives without a city
		"203.0.113.128/25": place("FR", "Paris"),            // a city without coordinates
		// malformed locations: NaN, infinity and values just off each end of the globe
		"203.0.113.64/26": place("ES", "Madrid", math.NaN(), -3.7),
		"203.0.113.16/29": place("ES", "Madrid", 40, math.Inf(1)),
		"203.0.113.32/29": place("ES", "Madrid", 95, -3.7),
		"203.0.113.40/29": place("ES", "Madrid", -95, -3.7),
		"203.0.113.48/29": place("ES", "Madrid", 40, 181),
		"203.0.113.56/29": place("ES", "Madrid", 40, -181),
		"2001:db8::/32":   place("NL", "Amsterdam", 52.3759, 4.8975),
	} {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			log.Fatal(err)
		}
		if err := w.Insert(network, data); err != nil {
			log.Fatal(err)
		}
	}
	write(w, path)
}

func writeASN(path string) {
	w, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoLite2-ASN", RecordSize: 24,
		IncludeReservedNetworks: true, Description: map[string]string{"en": "rlb-stats test data"}})
	if err != nil {
		log.Fatal(err)
	}
	_, network, err := net.ParseCIDR("192.0.2.0/24")
	if err != nil {
		log.Fatal(err)
	}
	if err := w.Insert(network, mmdbtype.Map{"autonomous_system_number": mmdbtype.Uint32(64496)}); err != nil {
		log.Fatal(err)
	}
	write(w, path)
}

func write(w *mmdbwriter.Tree, path string) {
	f, err := os.Create(path) //nolint:gosec // a path given on the command line
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	if _, err := w.WriteTo(f); err != nil {
		log.Fatal(err)
	}
}
