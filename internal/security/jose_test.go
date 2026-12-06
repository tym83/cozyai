package security

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
)

// Bound untrusted issuer JWK parsing before expensive RSA operations.
func TestJWKRejectsOversizedRSAModulus(t *testing.T) {
	for _, bits := range []int{2048, 4096, 4097, 8192} {
		t.Run(strconv.Itoa(bits), func(t *testing.T) {
			modulus := make([]byte, (bits+7)/8)
			modulus[0] = 1 << ((bits - 1) % 8)
			modulus[len(modulus)-1] |= 1
			raw := fmt.Sprintf(`{"kty":"RSA","n":%q,"e":"AQAB"}`, base64.RawURLEncoding.EncodeToString(modulus))
			var key jose.JSONWebKey
			err := json.Unmarshal([]byte(raw), &key)
			if (err != nil) != (bits > 4096) {
				t.Fatalf("parse %d-bit JWK: %v", bits, err)
			}
		})
	}
}
