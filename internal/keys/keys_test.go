package keys

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"testing"
)

func TestHandoverRoundTrip(t *testing.T) {
	priv, pub, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	ct, err := Encrypt(pub, "the-recovery-key")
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

func TestRefusesWeakKeys(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if _, err := Encrypt(base64.StdEncoding.EncodeToString(der), "x"); err == nil {
		t.Fatal("2048-bit key accepted")
	}
	if _, err := Encrypt("not base64!", "x"); err == nil {
		t.Fatal("garbage accepted")
	}
}
