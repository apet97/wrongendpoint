package brokers

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/twmb/franz-go/pkg/kmsg"
)

var kafkaTopic = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,248}$`)
var kafkaCRC = crc32.MakeTable(crc32.Castagnoli)

func Kafka() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Action("kafka.produce", "Kafka produce", "The leader returned a successful Produce response with acks=all for the approved partition.",
			connectors.Payload("Record value", connectors.MaxPayload), api.ConnectorField{Name: "key", Label: "Record key", MaxBytes: 1024}),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			return connectors.Stream(b, p) && kafkaTopic.MatchString(b.Resource) && b.Partition >= 0 && b.Qualifier == ""
		},
		CheckCredential: connectors.BasicOptional,
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			var key []byte
			if in.Key != nil {
				key = []byte(*in.Key)
			}
			value := []byte(connectors.Text(in.Payload))
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return kafkaProduce(ctx, c, b, a, key, value)
			}, nil
		},
	}
}

type kafkaWire struct {
	conn        io.ReadWriter
	correlation uint32
}

func (wire *kafkaWire) exchange(req kmsg.Request) kmsg.Response {
	wire.correlation++
	f := kmsg.NewRequestFormatter(kmsg.FormatterClientID("wrongendpoint"))
	frame := f.AppendRequest(nil, req, int32(wire.correlation))
	if _, err := wire.conn.Write(frame); err != nil {
		return nil
	}
	var length [4]byte
	if _, err := io.ReadFull(wire.conn, length[:]); err != nil {
		return nil
	}
	n := binary.BigEndian.Uint32(length[:])
	if n < 4 || n > 256<<10 {
		return nil
	}
	reply := make([]byte, n)
	if _, err := io.ReadFull(wire.conn, reply); err != nil || binary.BigEndian.Uint32(reply) != wire.correlation {
		return nil
	}
	resp := req.ResponseKind()
	if resp.ReadFrom(reply[4:]) != nil {
		return nil
	}
	return resp
}

func (wire *kafkaWire) authenticate(a *api.DestinationAuth) bool {
	if a == nil {
		return true
	}
	hello, ok := wire.exchange(&kmsg.SASLHandshakeRequest{Version: 1, Mechanism: "PLAIN"}).(*kmsg.SASLHandshakeResponse)
	if !ok || hello.ErrorCode != 0 {
		return false
	}
	auth, ok := wire.exchange(&kmsg.SASLAuthenticateRequest{SASLAuthBytes: []byte("\x00" + a.Username + "\x00" + a.Password)}).(*kmsg.SASLAuthenticateResponse)
	return ok && auth.ErrorCode == 0
}

func kafkaLeader(meta *kmsg.MetadataResponse, b connectors.Binding) bool {
	target, _ := url.Parse(b.Target)
	for _, t := range meta.Topics {
		if t.Topic == nil || *t.Topic != b.Resource || t.ErrorCode != 0 || t.IsInternal {
			continue
		}
		for _, p := range t.Partitions {
			if p.Partition != b.Partition || p.ErrorCode != 0 || p.Leader < 0 {
				continue
			}
			for _, broker := range meta.Brokers {
				if broker.NodeID == p.Leader {
					return strings.EqualFold(broker.Host, target.Hostname()) && strconv.Itoa(int(broker.Port)) == target.Port()
				}
			}
		}
	}
	return false
}

func kafkaBatch(key, value []byte) []byte {
	record := kmsg.Record{Key: key, Value: value}
	record.Length = int32(len(record.AppendTo(nil)) - 1)
	data := record.AppendTo(nil)
	now := time.Now().UnixMilli()
	batch := kmsg.RecordBatch{Length: int32(49 + len(data)), PartitionLeaderEpoch: -1, Magic: 2, FirstTimestamp: now, MaxTimestamp: now,
		ProducerID: -1, ProducerEpoch: -1, FirstSequence: -1, NumRecords: 1, Records: data}
	encoded := batch.AppendTo(nil)
	binary.BigEndian.PutUint32(encoded[17:21], crc32.Checksum(encoded[21:], kafkaCRC))
	return encoded
}

func kafkaProduce(ctx context.Context, c *outbound.Client, b connectors.Binding, a *api.DestinationAuth, key, value []byte) connectors.Status {
	conn, err := c.OpenStream(ctx, b.Target, b.Addr(), true)
	if err != nil {
		return connectors.Rejected
	}
	defer conn.Close()
	wire := kafkaWire{conn: conn}
	if !wire.authenticate(a) {
		return connectors.Rejected
	}
	meta, ok := wire.exchange(&kmsg.MetadataRequest{Version: 4, Topics: []kmsg.MetadataRequestTopic{{Topic: &b.Resource}}}).(*kmsg.MetadataResponse)
	// The attested peer must already be the leader. Metadata can only veto
	// the publish. It cannot open a new connection or change the resource.
	if !ok || !kafkaLeader(meta, b) {
		return connectors.Rejected
	}
	resp, ok := wire.exchange(&kmsg.ProduceRequest{Version: 3, Acks: -1, TimeoutMillis: 6000, Topics: []kmsg.ProduceRequestTopic{
		{Topic: b.Resource, Partitions: []kmsg.ProduceRequestTopicPartition{{Partition: b.Partition, Records: kafkaBatch(key, value)}}},
	}}).(*kmsg.ProduceResponse)
	if ok && len(resp.Topics) == 1 && resp.Topics[0].Topic == b.Resource {
		partitions := resp.Topics[0].Partitions
		if len(partitions) == 1 && partitions[0].Partition == b.Partition && partitions[0].ErrorCode == 0 {
			return connectors.Acknowledged
		}
	}
	return connectors.Ambiguous
}
