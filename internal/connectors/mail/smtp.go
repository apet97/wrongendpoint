package mail

import (
	"context"
	"encoding/base64"
	"mime"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func mailbox(s string) bool {
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Address == s && connectors.HeaderValue(s) && len(s) <= 254 &&
		strings.IndexFunc(s, func(r rune) bool { return r > 126 }) < 0
}

func SMTP() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Action("smtp.send", "SMTP send", "The relay accepted the message after DATA. Final delivery is independent.",
			connectors.Payload("Message body", 32<<10), api.ConnectorField{Name: "subject", Label: "Subject", Required: true, MaxBytes: 200}),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			return connectors.Stream(b, p) && mailbox(b.Resource) && mailbox(b.Qualifier)
		},
		CheckCredential: func(b connectors.Binding, a *api.DestinationAuth, _ *outbound.Policy) bool {
			return a == nil || strings.HasPrefix(b.Target, "tls:") && connectors.Basic(a)
		},
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			subject := connectors.Text(in.Subject)
			if !connectors.HeaderValue(subject) {
				return nil, connectors.ErrInput
			}
			encoded := base64.StdEncoding.EncodeToString([]byte(connectors.Text(in.Payload)))
			var body strings.Builder
			for len(encoded) > 76 {
				body.WriteString(encoded[:76] + "\r\n")
				encoded = encoded[76:]
			}
			body.WriteString(encoded + "\r\n")
			message := "From: " + b.Qualifier + "\r\nTo: " + b.Resource + "\r\nSubject: " + mime.QEncoding.Encode("UTF-8", subject) +
				"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" + body.String()
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return smtpSend(ctx, c, b, a, message)
			}, nil
		},
	}
}

func smtpSend(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, message string) connectors.Status {
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	u, _ := url.Parse(b.Target)
	client, err := smtp.NewClient(conn, u.Hostname())
	if err != nil {
		return connectors.Rejected
	}
	defer client.Close()
	if err := client.Hello("wrongendpoint"); err != nil {
		return connectors.Rejected
	}
	if a != nil && client.Auth(smtp.PlainAuth("", a.Username, a.Password, u.Hostname())) != nil {
		return connectors.Rejected
	}
	if client.Mail(b.Qualifier) != nil || client.Rcpt(b.Resource) != nil {
		return connectors.Rejected
	}
	data, err := client.Data()
	if err != nil {
		return connectors.Rejected
	}
	if _, err := data.Write([]byte(message)); err != nil {
		return connectors.Ambiguous
	}
	if err := data.Close(); err != nil {
		return connectors.Ambiguous
	}
	return connectors.Acknowledged
}
