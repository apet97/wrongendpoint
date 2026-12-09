package brokers

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"strings"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func MQTT() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Action("mqtt.publish", "MQTT publish", "The broker sent PUBACK for one QoS 1 PUBLISH. Subscriber delivery is independent.", connectors.Payload("Message", connectors.MaxPayload)),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			return connectors.Stream(b, p) && len(b.Resource) > 0 && len(b.Resource) <= 1024 && !strings.ContainsAny(b.Resource, "+#\x00") && b.Qualifier == ""
		},
		CheckCredential: connectors.BasicOptional,
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			payload := []byte(connectors.Text(in.Payload))
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return mqttPublish(ctx, c, b, a, payload)
			}, nil
		},
	}
}

func mqttString(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
}

func mqttPacket(header byte, body []byte) []byte {
	frame := []byte{header}
	n := len(body)
	for n >= 128 {
		frame = append(frame, byte(n%128)|0x80)
		n /= 128
	}
	return append(append(frame, byte(n)), body...)
}

func mqttPublish(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, payload []byte) connectors.Status {
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	// Clean session, no retain, no DUP flag. This client never reconnects or
	// retransmits an unacknowledged packet.
	flags := byte(2)
	if a != nil {
		flags |= 0xc0
	}
	connect := append(mqttString(nil, "MQTT"), 4, flags, 0, 0)
	connect = mqttString(connect, "we-"+ids.New()[:20])
	if a != nil {
		connect = mqttString(mqttString(connect, a.Username), a.Password)
	}
	reader := bufio.NewReader(conn)
	if _, err := conn.Write(mqttPacket(0x10, connect)); err != nil || !mqttAck(reader, 0x20, 0, 0) {
		return connectors.Rejected
	}
	publish := append(mqttString(nil, b.Resource), 0, 1)
	if _, err := conn.Write(mqttPacket(0x32, append(publish, payload...))); err != nil || !mqttAck(reader, 0x40, 0, 1) {
		return connectors.Ambiguous
	}
	return connectors.Acknowledged
}

func mqttAck(r io.Reader, header, first, second byte) bool {
	var packet [4]byte
	_, err := io.ReadFull(r, packet[:])
	return err == nil && packet == [4]byte{header, 2, first, second}
}
