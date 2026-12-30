package platform

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	X   string `json:"x"`
}

func PublicJWK(pub ed25519.PublicKey) JWK {
	return JWK{"OKP", "Ed25519", fmt.Sprintf("%x", sha256.Sum256(pub)), base64.RawURLEncoding.EncodeToString(pub)}
}

type Signer struct {
	key ed25519.PrivateKey
	pub ed25519.PublicKey
	jwk *JWK
}

func LoadSigner(path string) (*Signer, error) {
	if path == "" {
		return &Signer{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read TELEMETRY_SIGNING_KEY")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) > 0 {
		return nil, errors.New("expected a single PKCS8 PEM signing key")
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := raw.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("expected an Ed25519 signing key")
	}
	pub := key.Public().(ed25519.PublicKey)
	jwk := PublicJWK(pub)
	return &Signer{key, pub, &jwk}, nil
}

func (s *Signer) JWK() *JWK               { return s.jwk }
func (s *Signer) PublicKey() []byte       { return append([]byte(nil), s.pub...) }
func (s *Signer) Sign(data []byte) []byte { return ed25519.Sign(s.key, data) }
func (s *Signer) Verify(data, sig []byte) bool {
	return s.jwk != nil && ed25519.Verify(s.pub, data, sig)
}
func RequestHash(device string, body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(device+"\x00"+string(body))))
}
