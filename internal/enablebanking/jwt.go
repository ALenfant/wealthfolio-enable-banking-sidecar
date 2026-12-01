package enablebanking

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// JWT claims required by Enable Banking (DESIGN.md §5.3).
const (
	jwtIssuer   = "enablebanking.com"
	jwtAudience = "api.enablebanking.com"
	jwtTTL      = time.Hour       // EB accepts at most 86 400 s
	jwtBackdate = 2 * time.Minute // EB accepts iat ≤ ~1 min ahead of its clock; tolerate our clock running ahead
	jwtReuse    = 5 * time.Minute // cached tokens are reused while fresher than this
)

// ParsePrivateKey parses a PEM-encoded RSA private key (PKCS#1 or PKCS#8),
// as downloaded from the Enable Banking control panel. Keys under 2048 bits
// are rejected.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("private key: no PEM block found")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		key = k
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key: not an RSA key")
		}
		key = rk
	default:
		return nil, fmt.Errorf("private key: unsupported PEM type %q", block.Type)
	}
	if key.N.BitLen() < 2048 {
		return nil, fmt.Errorf("private key: %d-bit RSA key is too short (minimum 2048)", key.N.BitLen())
	}
	return key, nil
}

// signToken returns an RS256 JWT for the application.
func signToken(appID string, key *rsa.PrivateKey, now time.Time) (string, time.Time, error) {
	exp := now.Add(jwtTTL)
	// MapClaims keep "aud" a plain string, as documented by Enable Banking.
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": jwtIssuer,
		"aud": jwtAudience,
		"iat": now.Add(-jwtBackdate).Unix(),
		"exp": exp.Unix(),
	})
	tok.Header["kid"] = appID
	s, err := tok.SignedString(key)
	return s, exp, err
}
