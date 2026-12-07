package geo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLookup(t *testing.T) {
	db, err := Open("testdata/test.mmdb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	tests := []struct {
		ip   string
		want Location
	}{
		{ip: "192.0.2.17", want: Location{Country: "GB", City: "London"}},
		{ip: "::ffff:192.0.2.17", want: Location{Country: "GB", City: "London"}}, // an IPv4-mapped address as nginx may log it
		{ip: "198.51.100.5", want: Location{Country: "DE"}},                      // a country with no city
		{ip: "2001:db8::1", want: Location{Country: "NL", City: "Amsterdam"}},
		{ip: "10.0.0.1"},       // private, not in the database
		{ip: "203.0.113.9"},    // public, not in this database
		{ip: "not-an-address"}, // a $remote_addr that does not parse
		{ip: ""},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, db.Lookup(tc.ip), tc.ip)
	}
}

func TestOpenErrors(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "missing.mmdb"))
	require.Error(t, err)

	junk := filepath.Join(t.TempDir(), "junk.mmdb")
	require.NoError(t, os.WriteFile(junk, []byte("not a database"), 0o600))
	_, err = Open(junk)
	require.Error(t, err)

	_, err = Open("testdata/asn.mmdb")
	require.ErrorContains(t, err, `"GeoLite2-ASN" database`)
}

func TestCredit(t *testing.T) {
	db, err := Open("testdata/test.mmdb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	assert.Equal(t, "https://www.maxmind.com", db.Credit().URL, "the test database is a GeoLite2-City one")

	assert.Equal(t, Credit{Text: "IP geolocation by", Link: "DB-IP", URL: "https://db-ip.com"}, creditFor("DBIP-City-Lite"))
	assert.Equal(t, "https://db-ip.com", creditFor("DBIP-Country-Lite").URL)
	assert.Equal(t, "https://www.maxmind.com", creditFor("GeoLite2-Country").URL)
	assert.Equal(t, Credit{}, creditFor("GeoIP2-City"), "a commercial database asks for no credit")
}
