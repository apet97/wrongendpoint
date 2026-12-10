package gitsync

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"testing"
)

func TestManagedGitSyncPackExpansion(t *testing.T) {
	pack := func(expanded int) []byte {
		t.Helper()
		var b bytes.Buffer
		b.WriteString("PACK")
		_ = binary.Write(&b, binary.BigEndian, uint32(2))
		_ = binary.Write(&b, binary.BigEndian, uint32(1))
		first := byte(expanded&15) | (3 << 4)
		remaining := expanded >> 4
		if remaining != 0 {
			first |= 0x80
		}
		b.WriteByte(first)
		for remaining != 0 {
			part := byte(remaining & 0x7f)
			remaining >>= 7
			if remaining != 0 {
				part |= 0x80
			}
			b.WriteByte(part)
		}
		w := zlib.NewWriter(&b)
		repeat := bytes.Repeat([]byte{'x'}, 4096)
		for expanded > 0 {
			n := min(expanded, len(repeat))
			if _, err := w.Write(repeat[:n]); err != nil {
				t.Fatal(err)
			}
			expanded -= n
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		b.Write(make([]byte, 20))
		return b.Bytes()
	}
	if err := validateUpload(t.Context(), pack(8000)); err != nil {
		t.Fatal("bounded pack refused")
	}
	expanding := pack(maxExpandedPack + 1)
	if len(expanding) >= 1<<20 {
		t.Fatal("fixture did not represent a high expansion ratio")
	}
	if err := validateUpload(t.Context(), expanding); err == nil {
		t.Fatal("oversized expanded object reached Git")
	}
}
