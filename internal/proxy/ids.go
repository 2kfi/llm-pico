package proxy

import (
	"crypto/rand"
	"encoding/hex"
)

// newRequestID returns a random identifier for one request. It is echoed to
// clients as X-Request-Id so a reported failure can be correlated.
func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000000000"
	}
	return hex.EncodeToString(b[:])
}
