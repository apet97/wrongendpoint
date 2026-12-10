package gitsync

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"strconv"
)

const (
	maxExpandedPack = 64 << 20
	maxPackObjects  = 4096
)

// validateUpload bounds a complete protocol v0 pack before Git sees any
// compressed object. Git fetch keeps a single verified pack and a bounded
// index. Both inflated entries and reconstructed delta targets are charged.
func validateUpload(ctx context.Context, wire []byte) error {
	var sideband bytes.Buffer
	for len(wire) > 0 {
		if sideband.Len() == 0 && bytes.HasPrefix(wire, []byte("PACK")) {
			return validatePack(ctx, wire)
		}
		if len(wire) < 4 {
			return ErrGit
		}
		size, err := strconv.ParseUint(string(wire[:4]), 16, 16)
		if err != nil || size > uint64(len(wire)) {
			return ErrGit
		}
		wire = wire[4:]
		if size == 0 {
			continue
		}
		if size < 5 {
			return ErrGit
		}
		payload := wire[:size-4]
		wire = wire[size-4:]
		switch {
		case bytes.Equal(payload, []byte("NAK\n")), bytes.HasPrefix(payload, []byte("ACK ")):
		case payload[0] == 1:
			_, _ = sideband.Write(payload[1:])
		case payload[0] == 2:
		default:
			return ErrGit
		}
	}
	return validatePack(ctx, sideband.Bytes())
}

func validatePack(ctx context.Context, raw []byte) error {
	if len(raw) < 32 || !bytes.Equal(raw[:4], []byte("PACK")) ||
		(binary.BigEndian.Uint32(raw[4:8]) != 2 && binary.BigEndian.Uint32(raw[4:8]) != 3) {
		return ErrGit
	}
	objects := binary.BigEndian.Uint32(raw[8:12])
	if objects == 0 || objects > maxPackObjects {
		return ErrGit
	}
	body := bytes.NewReader(raw[12 : len(raw)-20])
	budget := uint64(maxExpandedPack)
	for range objects {
		if ctx.Err() != nil {
			return ErrGit
		}
		header, err := body.ReadByte()
		if err != nil {
			return ErrGit
		}
		kind := (header >> 4) & 7
		size, err := packSize(body, header, 4)
		if err != nil || size > budget {
			return ErrGit
		}
		budget -= size
		switch kind {
		case 1, 2, 3, 4:
		case 6:
			// Offset is validated by Git. Bound the encoding read here.
			for i := 0; ; i++ {
				value, err := body.ReadByte()
				if err != nil || i >= 8 {
					return ErrGit
				}
				if value&0x80 == 0 {
					break
				}
			}
		case 7:
			if _, err := body.Seek(20, io.SeekCurrent); err != nil {
				return ErrGit
			}
		default:
			return ErrGit
		}
		inflated, err := zlib.NewReader(body)
		if err != nil {
			return ErrGit
		}
		deltaTarget, err := validateObject(inflated, size, kind == 6 || kind == 7)
		closeErr := inflated.Close()
		if err != nil || closeErr != nil || deltaTarget > budget {
			return ErrGit
		}
		budget -= deltaTarget
	}
	if body.Len() != 0 {
		return ErrGit
	}
	return nil
}

func packSize(r io.ByteReader, first byte, bits uint) (uint64, error) {
	size := uint64(first) & ((uint64(1) << bits) - 1)
	for shift := bits; first&0x80 != 0; shift += 7 {
		next, err := r.ReadByte()
		if err != nil || shift >= 28 {
			return 0, ErrGit
		}
		size |= uint64(next&0x7f) << shift
		first = next
	}
	return size, nil
}

func validateObject(r io.Reader, size uint64, delta bool) (uint64, error) {
	var target uint64
	var consumed uint64
	if delta {
		// A delta starts with base and target size varints. Read only their
		// bounded headers, then charge the whole instruction stream as well.
		header := &objectReader{r: r}
		for range 2 {
			first, err := header.ReadByte()
			if err != nil {
				return 0, ErrGit
			}
			target, err = packSize(header, first, 7)
			if err != nil {
				return 0, err
			}
		}
		consumed = header.read
		if consumed > size {
			return 0, ErrGit
		}
	}
	n, err := io.Copy(io.Discard, io.LimitReader(r, int64(size-consumed)+1))
	if err != nil || uint64(n)+consumed != size {
		return 0, ErrGit
	}
	return target, nil
}

type objectReader struct {
	r    io.Reader
	read uint64
}

func (r *objectReader) ReadByte() (byte, error) {
	var b [1]byte
	n, err := io.ReadFull(r.r, b[:])
	r.read += uint64(n)
	return b[0], err
}
