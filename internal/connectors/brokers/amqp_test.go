package brokers

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestAMQPActionShutdown(t *testing.T) {
	for _, tt := range []struct {
		name   string
		server func(io.ReadWriter) error
		want   connectors.Status
	}{
		{"partial handshake", func(w io.ReadWriter) error {
			if _, err := io.CopyN(io.Discard, w, 8); err != nil {
				return err
			}
			// The first unexpected method terminates Open. The next can
			// leave the protocol reader waiting on the abandoned connection RPC.
			frame := brokerMethod(0, 10, 30, make([]byte, 8))
			_, err := w.Write(append(frame, frame...))
			return err
		}, connectors.Rejected},
		{"stalled confirm", func(w io.ReadWriter) error {
			if err := openFixtureAMQP(w); err != nil {
				return err
			}
			for range 2 { // content header and body
				if err := readFixtureAMQPFrame(w); err != nil {
					return err
				}
			}
			// An unsolicited connection method can leave the reader on
			// a connection RPC while the publisher awaits its confirm.
			_, err := w.Write(brokerMethod(0, 10, 30, make([]byte, 8)))
			return err
		}, connectors.Ambiguous},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := amqpGoroutines()
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			deadline, _ := ctx.Deadline()
			_ = client.SetDeadline(deadline)
			_ = peer.SetDeadline(deadline.Add(time.Second))
			serverDone := make(chan error, 1)
			go func() { serverDone <- tt.server(peer) }()
			b := connectors.Binding{Resource: "/:events", Qualifier: "bounded"}
			auth := &api.DestinationAuth{Username: "fixture", Password: "fixture"}
			result := make(chan connectors.Status, 1)
			go func() { result <- publishAMQP(ctx, client, b, auth, []byte("one")) }()
			select {
			case got := <-result:
				if got != tt.want {
					t.Fatalf("outcome %v, want %v", got, tt.want)
				}
			case <-time.After(time.Second):
				t.Fatal("AMQP shutdown exceeded its deadline")
			}
			if err := <-serverDone; err != nil {
				t.Fatal(err)
			}
			until := time.Now().Add(time.Second)
			for amqpGoroutines() > before && time.Now().Before(until) {
				time.Sleep(time.Millisecond)
			}
			if amqpGoroutines() > before {
				t.Fatal("AMQP protocol goroutines survived shutdown")
			}
		})
	}
}

func amqpGoroutines() int {
	stacks := make([]byte, 128<<10)
	n := runtime.Stack(stacks, true)
	return bytes.Count(stacks[:n], []byte("amqp091-go.(*Connection).reader(")) +
		bytes.Count(stacks[:n], []byte("amqp091-go.(*Connection).heartbeater("))
}

func brokerMethod(channel, class, method uint16, body []byte) []byte {
	frame := binary.BigEndian.AppendUint16([]byte{1}, channel)
	frame = binary.BigEndian.AppendUint32(frame, uint32(4+len(body)))
	frame = binary.BigEndian.AppendUint16(frame, class)
	frame = binary.BigEndian.AppendUint16(frame, method)
	return append(append(frame, body...), 0xce)
}

func readFixtureAMQPFrame(r io.Reader) error {
	var header [7]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	_, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(header[3:]))+1)
	return err
}

func openFixtureAMQP(w io.ReadWriter) error {
	if _, err := io.CopyN(io.Discard, w, 8); err != nil {
		return err
	}
	start := []byte{0, 9, 0, 0, 0, 0, 0, 0, 0, 5}
	start = append(start, "PLAIN"...)
	start = append(start, 0, 0, 0, 5)
	start = append(start, "en_US"...)
	if _, err := w.Write(brokerMethod(0, 10, 10, start)); err != nil {
		return err
	}
	if err := readFixtureAMQPFrame(w); err != nil {
		return err
	}
	if _, err := w.Write(brokerMethod(0, 10, 30, []byte{0, 1, 0, 0, 0x20, 0, 0, 0})); err != nil {
		return err
	}
	for range 2 {
		if err := readFixtureAMQPFrame(w); err != nil {
			return err
		}
	}
	for _, frame := range [][]byte{
		brokerMethod(0, 10, 41, []byte{0}),
		brokerMethod(1, 20, 11, make([]byte, 4)),
		brokerMethod(1, 85, 11, nil),
	} {
		if _, err := w.Write(frame); err != nil {
			return err
		}
		if err := readFixtureAMQPFrame(w); err != nil {
			return err
		}
	}
	// The final read has already consumed basic.publish.
	return nil
}
