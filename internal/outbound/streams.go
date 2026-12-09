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
	reader := bufio.NewReaderSize(limited, streamFrameBytes+2)
	var data []string
	size := 0
	eventType := "message"
	var readErr error
	var skipLF bool
	firstLine := true
	lineBuf := make([]byte, 0, streamFrameBytes)
	for {
		raw, err := readSSELine(reader, lineBuf, &skipLF)
		if err != nil {
			readErr = err
			break
		}
		line := string(raw)
		if firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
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
	case errors.Is(readErr, bufio.ErrBufferFull):
		result.Termination = "frame_size_limit"
	case limited.N == 0:
		result.Termination = "byte_limit"
	case !errors.Is(readErr, io.EOF):
		result.Termination = "disconnected"
	default:
		result.Termination = "end_of_stream"
	}
}

// SSE accepts CR, LF, and CRLF. A CR ends the line immediately. The
// optional LF is consumed on the next read, even across buffered reads.
func readSSELine(reader *bufio.Reader, buf []byte, skipLF *bool) ([]byte, error) {
	for {
		c, err := reader.ReadByte()
		if err != nil {
			return nil, err
		}
		if *skipLF {
			*skipLF = false
			if c == '\n' {
				continue
			}
		}
		switch c {
		case '\r', '\n':
			*skipLF = c == '\r'
			return buf, nil
		}
		if len(buf) == streamFrameBytes {
			return nil, bufio.ErrBufferFull
		}
		buf = append(buf, c)
	}
}

func settleWebSocket(ctx context.Context, result *Response, err error) {
	var closeErr websocket.CloseError
	switch {
	case errors.Is(err, websocket.ErrMessageTooBig):
		result.Termination = "frame_size_limit"
	case errors.As(err, &closeErr):
		result.CloseCode = int(closeErr.Code)
		switch closeErr.Code {
		case websocket.StatusNormalClosure, websocket.StatusGoingAway:
			result.Termination = "closed"
		case websocket.StatusAbnormalClosure:
			result.Termination = "disconnected"
		default:
			result.Termination = "peer_closed"
		}
	default:
		result.Termination = streamTermination(ctx)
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
			result := &Response{Status: resp.StatusCode, Headers: boundedHeaders(resp.Header), Termination: "handshake_rejected"}
			if ctx.Err() != nil {
				result.Termination = streamTermination(ctx)
				return result, classify(ctx, err)
			}
			return result, nil
		}
		return nil, classify(ctx, err)
	}
	defer conn.CloseNow() //nolint:errcheck
	conn.SetReadLimit(streamFrameBytes)
	result := &Response{Status: http.StatusSwitchingProtocols, Headers: boundedHeaders(resp.Header)}
	for _, frame := range req.Frames {
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			settleWebSocket(ctx, result, err)
			return result, nil
		}
	}
	for len(result.Frames) < streamFrames {
		kind, value, err := conn.Read(ctx)
		if err != nil {
			settleWebSocket(ctx, result, err)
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
