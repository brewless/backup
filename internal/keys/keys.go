// Package keys does the encryption of the recovery-key handover:
// RSA-OAEP with SHA-256 (WebCrypto's "RSA-OAEP" with hash SHA-256, called
// RSA-OAEP-256 in the contract) to a public key the browser or the CLI made.
package keys

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Algorithm is the contract's name for the handover encryption.
const Algorithm = "RSA-OAEP-256"

// MinBits is the smallest RSA key accepted (the contract asks for 3072).
const MinBits = 3072

// ParsePublicKey reads a base64 SPKI (DER) public key, as WebCrypto exports it.
// PEM is accepted too, for the command line.
func ParsePublicKey(b64 string) (*rsa.PublicKey, error) {
	s := strings.TrimSpace(b64)
	if strings.HasPrefix(s, "-----BEGIN") {
		lines := []string{}
		for _, l := range strings.Split(s, "\n") {
			if !strings.HasPrefix(l, "-----") {
				lines = append(lines, strings.TrimSpace(l))
			}
		}
		s = strings.Join(lines, "")
	}
	der, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("public key is not base64: %w", err)
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("public key is not SPKI: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("public key is not RSA")
	}
	if rsaPub.N.BitLen() < MinBits {
		return nil, fmt.Errorf("public key has %d bits, at least %d are required", rsaPub.N.BitLen(), MinBits)
	}
	return rsaPub, nil
}

// Encrypt encrypts the recovery key password to the public key and returns
// base64 ciphertext.
func Encrypt(publicKeyB64, password string) (string, error) {
	pub, err := ParsePublicKey(publicKeyB64)
	if err != nil {
		return "", err
	}
	ct, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(password), nil)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

// Decrypt is the other half (CLI and tests).
func Decrypt(priv *rsa.PrivateKey, ciphertextB64 string) (string, error) {
	ct, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil {
		return "", err
	}
	pt, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, priv, ct, nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// NewKeyPair makes a 3072-bit key pair and returns it with the base64 SPKI
// public key (CLI fallback and tests).
func NewKeyPair() (*rsa.PrivateKey, string, error) {
	priv, err := rsa.GenerateKey(rand.Reader, MinBits)
	if err != nil {
		return nil, "", err
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, "", err
	}
	return priv, base64.StdEncoding.EncodeToString(der), nil
}
