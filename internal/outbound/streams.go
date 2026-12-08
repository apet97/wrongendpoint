package outbound

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

const streamFrameBytes = 8 << 10
const streamFrames = 16
const streamBytes = 128 << 10

type Frame struct {
	Type string `json:"type"`
	Data []byte `json:"data"`
}

func streamTermination(ctx context.Context) string {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return "deadline"
	case context.Canceled:
		return "cancelled"
	default:
		return "disconnected"
	}
}

func readEventStream(ctx context.Context, body io.Reader, result *Response) {
	limited := &io.LimitedReader{R: body, N: streamBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 1024), streamFrameBytes+1)
	var data []string
	size := 0
	eventType := "message"
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) != 0 {
				result.Frames = append(result.Frames, Frame{Type: eventType, Data: []byte(strings.Join(data, "\n"))})
				if len(result.Frames) == streamFrames {
					result.Termination = "frame_limit"
					return
				}
			}
			data, size, eventType = nil, 0, "message"
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			size += len(value) + 1
			if size > streamFrameBytes {
				result.Termination = "frame_size_limit"
				return
			}
			data = append(data, value)
		case "event":
			if value != "" {
				eventType = value
			}
		}
	}
	switch {
	case ctx.Err() != nil:
		result.Termination = streamTermination(ctx)
	case limited.N == 0:
		result.Termination = "byte_limit"
	case scanner.Err() != nil:
		result.Termination = "incomplete"
	default:
		result.Termination = "end_of_stream"
	}
}

// Only this internally constructed handshake may bypass hop-header removal.
// The HTTP/1 transport still uses the guarded dialect, TLS and peer policy.
func (c *Client) webSocket(ctx context.Context, req Request, h http.Header) (*Response, error) {
	tr := c.transport.Clone()
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	conn, resp, err := websocket.Dial(ctx, req.URL, &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: h, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil {
			return &Response{Status: resp.StatusCode, Termination: "handshake_rejected"}, nil
		}
		return nil, classify(ctx, err)
	}
	defer conn.CloseNow() //nolint:errcheck
	conn.SetReadLimit(streamFrameBytes)
	result := &Response{Status: http.StatusSwitchingProtocols}
	for _, frame := range req.Frames {
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			result.Termination = streamTermination(ctx)
			return result, nil
		}
	}
	for len(result.Frames) < streamFrames {
		kind, value, err := conn.Read(ctx)
		if err != nil {
			var closeErr websocket.CloseError
			switch {
			case errors.As(err, &closeErr):
				result.Termination = "closed"
			default:
				result.Termination = streamTermination(ctx)
			}
			return result, nil
		}
		frameType := "binary"
		if kind == websocket.MessageText {
			frameType = "text"
		}
		result.Frames = append(result.Frames, Frame{Type: frameType, Data: value})
	}
	result.Termination = "frame_limit"
	return result, nil
}
