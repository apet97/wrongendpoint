package brokers

import (
	"context"
	"io"
	"strings"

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

type amqpStream struct {
	io.Reader
	io.Writer
	io.Closer
}

func amqpPublish(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, payload []byte) connectors.Status {
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	vhost, exchange, _ := strings.Cut(b.Resource, ":")
	broker, err := amqp.Open(amqpStream{conn, conn, conn}, amqp.Config{Vhost: vhost, SASL: []amqp.Authentication{&amqp.PlainAuth{Username: a.Username, Password: a.Password}},
		Locale: "en_US", ChannelMax: 1, FrameSize: 8192, Properties: amqp.Table{"product": "WrongEndpoint"}})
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
