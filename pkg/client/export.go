package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

func CopyExport(dst io.Writer, src io.Reader) (int, error) {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	count := 0
	var ended, failed bool
	for sc.Scan() {
		if ended {
			return count, errors.New("incomplete export: unexpected record after end")
		}
		var record *struct {
			Kind     string `json:"kind"`
			Count    *int   `json:"count"`
			Complete bool   `json:"complete"`
		}
		if err := json.Unmarshal(sc.Bytes(), &record); err != nil || record == nil {
			return count, fmt.Errorf("incomplete export: expected a JSON object at line %d", count+1)
		}
		if _, err := dst.Write(append(sc.Bytes(), '\n')); err != nil {
			return count, fmt.Errorf("write export: %w", err)
		}
		switch record.Kind {
		case "error":
			failed = true
		case "end":
			ended = true
			if failed || !record.Complete || record.Count == nil || *record.Count != count {
				return count, fmt.Errorf("incomplete export: end record does not confirm %d data lines", count)
			}
		default:
			count++
		}
	}
	if err := sc.Err(); err != nil {
		return count, fmt.Errorf("incomplete export: %w", err)
	}
	if !ended {
		return count, errors.New("incomplete export: missing end record")
	}
	return count, nil
}

func (c *Client) BoundedConfiguration(ctx context.Context) ([]json.RawMessage, error) {
	r, err := c.ExportStream(ctx, "configuration", nil)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	const maxBytes = 512 << 10
	b, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBytes {
		return nil, errors.New("configuration exceeds 512 KiB; use wrongendpoint export --type configuration")
	}
	n, err := CopyExport(io.Discard, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	items := make([]json.RawMessage, 0, n)
	dec := json.NewDecoder(bytes.NewReader(b))
	for range n {
		var item json.RawMessage
		if err := dec.Decode(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}
