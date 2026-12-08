package secrets

import (
	"bytes"
	"testing"
)

func TestMixedKeyWorkspaceEnvelope(t *testing.T) {
	material := map[uint32][]byte{0: bytes.Repeat([]byte{4}, 32), 1: bytes.Repeat([]byte{7}, 32), 2: bytes.Repeat([]byte{7}, 32)}
	legacy, _ := New(material[0])
	ring, _ := NewKeyring(1, material)
	for _, workspace := range []string{"", "workspace-a"} {
		old, current := legacy, ring
		if workspace != "" {
			old, _ = legacy.EventWorkspace(workspace)
			current, _ = ring.EventWorkspace(workspace)
		}
		previous, err := old.Seal([]byte{0, 1, 2, 255}, "owner")
		if err != nil {
			t.Fatal(err)
		}
		updated, err := current.Rewrap(previous, "owner")
		if err != nil {
			t.Fatal(err)
		}
		for id, ct := range [][]byte{previous, updated} {
			v, err := KeyID(ct)
			if err != nil || v != uint32(id) {
				t.Fatalf("envelope key %d: %v", v, err)
			}
			plaintext, err := current.Open(ct, "owner")
			if err != nil || !bytes.Equal(plaintext, []byte{0, 1, 2, 255}) {
				t.Fatal("mixed key read failed", err)
			}
		}
		updated[4] = 2
		if _, err := current.Open(updated, "owner"); err == nil {
			t.Fatal("the authenticated key ID was replaceable")
		}
	}
}
