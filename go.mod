module github.com/umputun/rlb-stats

go 1.26.0

// keep listeners on plain TCP: Go enables Multipath TCP on Linux listen sockets by default since 1.24,
// and the demonstrated CVE-2026-98432 exploit goes through MPTCP; GODEBUG=multipathtcp=2 at run time restores it
godebug multipathtcp=0

require (
	github.com/go-pkgz/lgr v0.14.0
	github.com/go-pkgz/rest v1.26.0
	github.com/go-pkgz/routegroup v1.6.3
	github.com/jessevdk/go-flags v1.6.1
	github.com/oschwald/maxminddb-golang/v2 v2.9.1
	github.com/stretchr/testify v1.12.1
	go.etcd.io/bbolt v1.5.1
)

require (
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)
