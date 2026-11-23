package mail

import "crypto/tls"

// tlsConfig asks for TLS 1.3. Some older mail servers stop at 1.2, and they have
// to be allowed by name in the configuration rather than by a quiet downgrade.
func tlsConfig(host string, allowTLS12 bool) *tls.Config {
	minimum := uint16(tls.VersionTLS13)
	if allowTLS12 {
		minimum = tls.VersionTLS12
	}
	return &tls.Config{ServerName: host, MinVersion: minimum}
}
