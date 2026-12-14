// Package keys does the encryption of the recovery-key handover to a public
// key the browser or the CLI made. Two algorithms, named as in the contract:
//
//   - HPKE-MLKEM768X25519: HPKE (RFC 9180, base mode) with the hybrid KEM
//     MLKEM768-X25519, a.k.a. X-Wing (KEM 0x647a), HKDF-SHA256 (0x0001) and
//     AES-256-GCM (0x0002), info "brewless recovery key". The public key is
//     the KEM's serialized key (1216 bytes), base64; the ciphertext is the
//     encapsulated key followed by the sealed recovery key, base64. The
//     recovery key stays secret while either X25519 or ML-KEM-768 holds,
//     also against a recording decrypted later with a quantum computer.
//   - RSA-OAEP-256: RSA-OAEP with SHA-256 (WebCrypto's "RSA-OAEP" with hash
//     SHA-256) to a 3072-bit SPKI key. Kept for consoles and CLIs from before
//     the hybrid KEM.
package keys

import (
	"crypto/hpke"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Algorithm names in the contract.
const (
	AlgorithmHPKE = "HPKE-MLKEM768X25519"
	AlgorithmRSA  = "RSA-OAEP-256"
)

// Algorithm is the name a request without one means: the RSA handover of
// consoles and CLIs that predate the hybrid KEM.
const Algorithm = AlgorithmRSA

// MinBits is the smallest RSA key accepted (the contract asks for 3072).
const MinBits = 3072

// Info binds a sealed handover to its purpose (HPKE's info parameter).
var Info = []byte("brewless recovery key")

func suite() (hpke.KEM, hpke.KDF, hpke.AEAD) {
	return hpke.MLKEM768X25519(), hpke.HKDFSHA256(), hpke.AES256GCM()
}

// Normalize gives the algorithm a request names, or the default for none.
// An unknown name is an error.
func Normalize(algorithm string) (string, error) {
	switch algorithm {
	case "":
		return Algorithm, nil
	case AlgorithmHPKE, AlgorithmRSA:
		return algorithm, nil
	}
	return "", fmt.Errorf("unknown handover algorithm %q", algorithm)
}

// Check tells whether the public key fits the algorithm, before any key is
// added to a repository.
func Check(algorithm, publicKeyB64 string) error {
	algorithm, err := Normalize(algorithm)
	if err != nil {
		return err
	}
	if algorithm == AlgorithmHPKE {
		_, err = parseHybrid(publicKeyB64)
		return err
	}
	_, err = ParsePublicKey(publicKeyB64)
	return err
}

func parseHybrid(b64 string) (hpke.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("public key is not base64: %w", err)
	}
	kem, _, _ := suite()
	pub, err := kem.NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("public key is not an MLKEM768-X25519 key: %w", err)
	}
	return pub, nil
}

// ParsePublicKey reads a base64 SPKI (DER) RSA public key, as WebCrypto
// exports it. PEM is accepted too, for the command line.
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

// Encrypt encrypts the recovery key password to the public key with the
// algorithm the request named and returns base64 ciphertext.
func Encrypt(algorithm, publicKeyB64, password string) (string, error) {
	algorithm, err := Normalize(algorithm)
	if err != nil {
		return "", err
	}
	if algorithm == AlgorithmHPKE {
		pub, err := parseHybrid(publicKeyB64)
		if err != nil {
			return "", err
		}
		_, kdf, aead := suite()
		ct, err := hpke.Seal(pub, kdf, aead, Info, []byte(password))
		if err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(ct), nil
	}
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

// Decrypt is the RSA half (CLI and tests).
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

// OpenHybrid is the HPKE half (tests and the offline tool).
func OpenHybrid(priv hpke.PrivateKey, ciphertextB64 string) (string, error) {
	ct, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil {
		return "", err
	}
	_, kdf, aead := suite()
	pt, err := hpke.Open(priv, kdf, aead, Info, ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// NewKeyPair makes a 3072-bit RSA key pair and returns it with the base64
// SPKI public key (tests).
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

// NewHybridKeyPair makes an MLKEM768-X25519 key pair and returns it with the
// base64 public key (tests).
func NewHybridKeyPair() (hpke.PrivateKey, string, error) {
	kem, _, _ := suite()
	priv, err := kem.GenerateKey()
	if err != nil {
		return nil, "", err
	}
	return priv, base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}
