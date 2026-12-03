package secrets

import (
	"bytes"
	"testing"
)

func TestSealOpen(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	box, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := box.Seal([]byte("whsec_secret"), "endpoint_secret:ws1:ep1")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("whsec_secret")) {
		t.Fatal("ciphertext contains the plaintext")
	}
	pt, err := box.Open(ct, "endpoint_secret:ws1:ep1")
	if err != nil || string(pt) != "whsec_secret" {
		t.Fatalf("open: %q %v", pt, err)
	}
	// A ciphertext moved to another owner must not decrypt.
	if _, err := box.Open(ct, "endpoint_secret:ws2:ep1"); err == nil {
		t.Fatal("context binding is not enforced")
	}
	// Tampering is detected.
	bad := append([]byte{}, ct...)
	bad[len(bad)-1] ^= 1
	if _, err := box.Open(bad, "endpoint_secret:ws1:ep1"); err == nil {
		t.Fatal("tampered ciphertext was accepted")
	}
	// A different instance key cannot read it.
	other, _ := New(bytes.Repeat([]byte{8}, 32))
	if _, err := other.Open(ct, "endpoint_secret:ws1:ep1"); err == nil {
		t.Fatal("wrong key accepted")
	}
	// Nonces are random: equal plaintexts give different ciphertexts.
	ct2, _ := box.Seal([]byte("whsec_secret"), "endpoint_secret:ws1:ep1")
	if bytes.Equal(ct, ct2) {
		t.Fatal("ciphertexts must differ")
	}
	if _, err := New([]byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := box.Open([]byte{1, 2, 3}, "x"); err == nil {
		t.Fatal("short ciphertext accepted")
	}
	if Hint("whsec_abcdefgh") != "…efgh" || Hint("short") != "…" {
		t.Fatal("hint")
	}
}
