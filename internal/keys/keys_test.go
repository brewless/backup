package keys

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

func TestHandoverRoundTrip(t *testing.T) {
	priv, pub, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	ct, err := Encrypt(AlgorithmRSA, pub, "the-recovery-key")
	if err != nil {
		t.Fatal(err)
	}
	if len(ct) < 100 {
		t.Fatal("ciphertext too short for the schema")
	}
	pt, err := Decrypt(priv, ct)
	if err != nil || pt != "the-recovery-key" {
		t.Fatal(pt, err)
	}
}

func TestNoAlgorithmMeansRSA(t *testing.T) {
	priv, pub, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	ct, err := Encrypt("", pub, "the-recovery-key")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := Decrypt(priv, ct); err != nil || pt != "the-recovery-key" {
		t.Fatal(pt, err)
	}
}

func TestHybridHandoverRoundTrip(t *testing.T) {
	priv, pub, err := NewHybridKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(AlgorithmHPKE, pub); err != nil {
		t.Fatal(err)
	}
	ct, err := Encrypt(AlgorithmHPKE, pub, "the-recovery-key")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(ct)
	// 1120 bytes of encapsulated key, the password and a 16-byte tag.
	if len(raw) != 1120+len("the-recovery-key")+16 {
		t.Fatalf("ciphertext is %d bytes", len(raw))
	}
	pt, err := OpenHybrid(priv, ct)
	if err != nil || pt != "the-recovery-key" {
		t.Fatal(pt, err)
	}
}

func TestHybridSuiteIsXWing(t *testing.T) {
	kem, kdf, aead := suite()
	if kem.ID() != 0x647a || kdf.ID() != 0x0001 || aead.ID() != 0x0002 {
		t.Fatalf("suite %#x/%#x/%#x", kem.ID(), kdf.ID(), aead.ID())
	}
}

func TestKeyMustFitTheAlgorithm(t *testing.T) {
	_, rsaPub, _ := NewKeyPair()
	_, hybridPub, _ := NewHybridKeyPair()
	if err := Check(AlgorithmHPKE, rsaPub); err == nil {
		t.Fatal("RSA key accepted for HPKE")
	}
	if err := Check(AlgorithmRSA, hybridPub); err == nil {
		t.Fatal("hybrid key accepted for RSA")
	}
	if err := Check("ECIES", hybridPub); err == nil {
		t.Fatal("unknown algorithm accepted")
	}
}

func TestRefusesWeakKeys(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if _, err := Encrypt(AlgorithmRSA, base64.StdEncoding.EncodeToString(der), "x"); err == nil {
		t.Fatal("2048-bit key accepted")
	}
	if _, err := Encrypt(AlgorithmRSA, "not base64!", "x"); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := Encrypt(AlgorithmHPKE, "not base64!", "x"); err == nil {
		t.Fatal("garbage accepted")
	}
}

// vector is the handover the console and the CLI test against: a fixed
// private key (the 32-byte X-Wing seed) and a ciphertext this package made.
type vector struct {
	Algorithm  string `json:"algorithm"`
	PrivateKey string `json:"private_key_hex"`
	PublicKey  string `json:"public_key"`
	Ciphertext string `json:"ciphertext"`
	Plaintext  string `json:"plaintext"`
}

const vectorFile = "testdata/hpke-mlkem768x25519.json"

// TestHybridVector opens the shared vector; with BB_WRITE_VECTOR=1 it
// writes a new one first.
func TestHybridVector(t *testing.T) {
	kem, _, _ := suite()
	if os.Getenv("BB_WRITE_VECTOR") == "1" {
		seed, _ := hex.DecodeString("7f9c2ba4e88f827d616045507605853ed73b8093f6efbc88eb1a6eacfa66ef26")
		priv, err := kem.NewPrivateKey(seed)
		if err != nil {
			t.Fatal(err)
		}
		pub := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
		ct, err := Encrypt(AlgorithmHPKE, pub, "dGhlLXJlY292ZXJ5LWtleS1vZi10aGUtdGVzdC12ZWN0b3I")
		if err != nil {
			t.Fatal(err)
		}
		out, _ := json.MarshalIndent(vector{AlgorithmHPKE, hex.EncodeToString(seed), pub, ct, "dGhlLXJlY292ZXJ5LWtleS1vZi10aGUtdGVzdC12ZWN0b3I"}, "", "  ")
		if err := os.WriteFile(vectorFile, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(vectorFile)
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	seed, _ := hex.DecodeString(v.PrivateKey)
	priv, err := kem.NewPrivateKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	if base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()) != v.PublicKey {
		t.Fatal("the vector's public key does not belong to its private key")
	}
	if pt, err := OpenHybrid(priv, v.Ciphertext); err != nil || pt != v.Plaintext {
		t.Fatal(pt, err)
	}
}
