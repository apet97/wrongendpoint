package brokers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var natsSubject = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

func NATS() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Action("nats.publish", "NATS publish", "The Core NATS server processed PUB before replying to PING. The receipt covers server processing.", connectors.Payload("Message", connectors.MaxPayload)),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			return connectors.Stream(b, p) && len(b.Resource) <= 255 && natsSubject.MatchString(b.Resource) && b.Qualifier == ""
		},
		CheckCredential: func(_ connectors.Binding, a *api.DestinationAuth, _ *outbound.Policy) bool {
			return a == nil || connectors.Basic(a) || a.Type == "bearer" && a.Token != ""
		},
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			payload := connectors.Text(in.Payload)
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return natsPublish(ctx, c, b, a, payload)
			}, nil
		},
	}
}

func natsPublish(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, payload string) connectors.Status {
	// TLS is handshake-first. The server's INFO updates never change the pinned peer.
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	reader := bufio.NewReaderSize(conn, 16<<10)
	line, err := natsLine(reader)
	if err != nil || !strings.HasPrefix(line, "INFO ") {
		return connectors.Rejected
	}
	options := map[string]any{"verbose": false, "pedantic": true, "tls_required": strings.HasPrefix(b.Target, "tls:")}
	if a != nil {
		if a.Type == "bearer" {
			options["auth_token"] = a.Token
		} else {
			options["user"], options["pass"] = a.Username, a.Password
		}
	}
	payloadOptions, _ := json.Marshal(options)
	if _, err := fmt.Fprintf(conn, "CONNECT %s\r\nPING\r\n", payloadOptions); err != nil || !natsPong(conn, reader) {
		return connectors.Rejected
	}
	if _, err := fmt.Fprintf(conn, "PUB %s %d\r\n%s\r\nPING\r\n", b.Resource, len(payload), payload); err != nil || !natsPong(conn, reader) {
		return connectors.Ambiguous
	}
	return connectors.Acknowledged
}

func natsLine(reader *bufio.Reader) (string, error) {
	b, err := reader.ReadSlice('\n')
	return strings.TrimSuffix(string(b), "\r\n"), err
}

func natsPong(w io.Writer, reader *bufio.Reader) bool {
	for range 16 {
		line, err := natsLine(reader)
		if err != nil {
			return false
		}
		switch {
		case line == "PONG":
			return true
		case line == "PING":
			if _, err := io.WriteString(w, "PONG\r\n"); err != nil {
				return false
			}
		case strings.HasPrefix(line, "INFO "):
		default:
			return false
		}
	}
	return false
}
