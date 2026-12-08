package brokers

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	amqp "github.com/rabbitmq/amqp091-go"
)

func AMQP() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Required(connectors.Action("amqp.publish", "AMQP publish", "The broker confirmed a mandatory publish without an unroutable return.", connectors.Payload("Message", connectors.MaxPayload))),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			vhost, exchange, ok := strings.Cut(b.Resource, ":")
			return connectors.Stream(b, p) && ok && len(vhost) > 0 && len(vhost) <= 255 &&
				len(exchange) > 0 && len(exchange) <= 255 && len(b.Qualifier) > 0 && len(b.Qualifier) <= 255 &&
				connectors.HeaderValue(b.Resource+b.Qualifier)
		},
		CheckCredential: connectors.BasicRequired,
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			payload := []byte(connectors.Text(in.Payload))
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return amqpPublish(ctx, c, b, a, payload)
			}, nil
		},
	}
}

// Keep the invocation's socket deadlines under our control. In particular,
// Open cannot clear them and CloseDeadline tears down local protocol state
// without waiting for a peer handshake on this io.ReadWriteCloser.
type amqpStream struct {
	conn      net.Conn
	reader    *bufio.Reader
	remaining int
	channel   atomic.Bool
}

func (s *amqpStream) Close() error { return s.conn.Close() }

func (s *amqpStream) Write(p []byte) (int, error) {
	if len(p) >= 11 && p[0] == 1 && binary.BigEndian.Uint16(p[1:3]) == 1 &&
		binary.BigEndian.Uint32(p[7:11]) == (20<<16|10) { // channel.open
		s.channel.Store(true)
	}
	return s.conn.Write(p)
}

func (s *amqpStream) Read(p []byte) (int, error) {
	if s.remaining == 0 {
		const header = 7
		h, err := s.reader.Peek(header)
		if err != nil {
			return 0, err
		}
		kind, channel, size := h[0], binary.BigEndian.Uint16(h[1:3]), binary.BigEndian.Uint32(h[3:7])
		if size > 8192-header-1 || !s.allowedFrame(kind, channel, size) {
			return 0, errors.New("unexpected AMQP publisher frame")
		}
		s.remaining = header + int(size) + 1 // includes the frame-end octet
	}
	n, err := s.reader.Read(p[:min(len(p), s.remaining)])
	s.remaining -= n
	return n, err
}

// Only forward the frame families used by a single publisher. In particular
// the library's unexpected-channel handler can start a blocking close RPC.
func (s *amqpStream) allowedFrame(kind byte, channel uint16, size uint32) bool {
	if channel != 0 && (channel != 1 || !s.channel.Load()) {
		return false
	}
	switch kind {
	case 1: // method
		if size < 4 {
			return false
		}
		h, err := s.reader.Peek(11)
		if err != nil {
			return false
		}
		class, method := binary.BigEndian.Uint16(h[7:9]), binary.BigEndian.Uint16(h[9:11])
		if channel == 0 {
			return class == 10 // connection methods
		}
		if class == 20 && method == 40 { // channel.close
			s.channel.Store(false)
		}
		return (class == 20 && (method == 11 || method == 40)) || (class == 85 && method == 11) ||
			(class == 60 && (method == 50 || method == 80 || method == 120))
	case 2, 3: // returned-message content
		return channel == 1
	case 8: // heartbeat
		return channel == 0 && size == 0
	default:
		return false
	}
}

func amqpPublish(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, payload []byte) connectors.Status {
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	return publishAMQP(ctx, conn, b, a, payload)
}

func publishAMQP(ctx context.Context, conn net.Conn, b connectors.Binding, a *api.DestinationAuth, payload []byte) connectors.Status {
	vhost, exchange, _ := strings.Cut(b.Resource, ":")
	broker, err := amqp.Open(&amqpStream{conn: conn, reader: bufio.NewReader(conn)}, amqp.Config{Vhost: vhost, SASL: []amqp.Authentication{&amqp.PlainAuth{Username: a.Username, Password: a.Password}},
		Locale: "en_US", ChannelMax: 1, FrameSize: 8192, Properties: amqp.Table{"product": "WrongEndpoint"}})
	// Open returns the connection even when the handshake fails. Explicit
	// shutdown releases readers and channels blocked on the library's RPCs.
	var once sync.Once
	shutdown := func() {
		once.Do(func() { _ = broker.CloseDeadline(time.Now()) })
	}
	stop := context.AfterFunc(ctx, shutdown)
	defer func() {
		stop()
		shutdown()
	}()

	if err != nil {
		return connectors.Rejected
	}
	ch, err := broker.Channel()
	if err != nil || ch.Confirm(false) != nil {
		return connectors.Rejected
	}
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	confirmation, err := ch.PublishWithDeferredConfirmWithContext(ctx, exchange, b.Qualifier, true, false, amqp.Publishing{
		ContentType: "application/octet-stream", DeliveryMode: amqp.Persistent, Body: payload,
	})
	if err != nil {
		return connectors.Ambiguous
	}
	ack, err := confirmation.WaitContext(ctx)
	// RabbitMQ orders basic.return before the confirm. Inspect the buffered
	// return even when both notifications are ready at the same time.
	select {
	case _, ok := <-returns:
		if ok {
			return connectors.Unroutable
		}
	default:
	}
	if err != nil || !ack {
		return connectors.Ambiguous
	}
	return connectors.Acknowledged
}
