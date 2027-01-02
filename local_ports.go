// File: local_ports.go
// The local port that each release channel listens on.
//
// The four channels (prod / dev / stg / beta) are separate app bundles with
// separate config directories (EnvConfigSuffix, see paths.go), so a developer
// legitimately runs two or more of them side by side on one machine. Every
// machine-local resource therefore has to be keyed by channel: on 2026-09-09 two
// channels shared one, and prod never reached Pub/Sub.
package main

// browserIdentityPorts are the ports of the browser identity endpoint
// (browser_identity.go). The platform's own pages know them too.
var browserIdentityPorts = map[string]int{"prod": 7682, "dev": 7683, "stg": 7684, "beta": 7685}

// browserIdentityPort returns the loopback port the given channel's browser
// identity endpoint listens on; ok is false for a channel that has none.
func browserIdentityPort(environment string) (port int, ok bool) {
	port, ok = browserIdentityPorts[environment]
	return port, ok
}
