package integration

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors/testfixture"
	"github.com/apet97/wrongendpoint/pkg/api"
	amqp "github.com/rabbitmq/amqp091-go"
)

func TestNATSAction(t *testing.T) { natsAction(t, false) }

func natsAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	nats := testfixture.Start(t, "4222", nil, "nats:2.11-alpine")
	var sub net.Conn
	var lines *bufio.Reader
	testfixture.Wait(t, func() bool {
		conn, err := net.DialTimeout("tcp", nats.Addr, 250*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		reader := bufio.NewReader(conn)
		if info, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(info, "INFO ") {
			conn.Close()
			return false
		}
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		sub, lines = conn, reader
		return true
	})
	defer sub.Close()
	if _, err := io.WriteString(sub, "CONNECT {\"verbose\":false}\r\nSUB approved.nats 7\r\nPING\r\n"); err != nil {
		t.Fatal(err)
	}
	if pong, err := lines.ReadString('\n'); err != nil || pong != "PONG\r\n" {
		t.Fatal("NATS subscriber not ready")
	}
	ln := testfixture.Listen(t)
	dials := testfixture.Proxy(t, ln, nats.Addr, testfixture.Copy)
	b := f.binding("nats.publish", "tcp://"+ln.Addr().String())
	b.Resource = "approved.nats"
	f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Payload: textValue("NATS fixture")}
	f.deniedInOtherWorkspace(b, in)
	f.acknowledge(b, "publish", in, workflow)
	header, err := lines.ReadString('\n')
	if err != nil || header != "MSG approved.nats 7 12\r\n" {
		t.Fatalf("NATS subscriber got %q (%v)", header, err)
	}
	data, err := lines.ReadString('\n')
	if err != nil || data != "NATS fixture\r\n" {
		t.Fatalf("NATS subscriber received %q", data)
	}
	// A different approved subject has no subscriber. Server PONG still
	// acknowledges its processing of the publish.
	empty := f.binding("nats.publish", b.Target)
	empty.Resource = "no.subscriber"
	f.c.Post("/connectors", f.proof(empty)).Want(201)
	f.assertReceipt(empty, f.invoke(empty, "unobserved", in), "acknowledged")
	sqlExec(f.fixture, `UPDATE workspaces SET outbound_per_minute=2 WHERE id=$1`, f.c.Workspace)
	f.invoke(b, "over-budget", in).Want(429)
	if dials.Load() != 2 {
		t.Fatal("denied NATS invocation reached the server")
	}
}

func mqttRead(r *bufio.Reader) (byte, []byte, error) {
	header, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, mul := 0, 1
	for range 4 {
		digit, err := r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		n += int(digit&127) * mul
		if digit&128 == 0 {
			if n > 128<<10 {
				return 0, nil, io.ErrShortBuffer
			}
			payload := make([]byte, n)
			_, err = io.ReadFull(r, payload)
			return header, payload, err
		}
		mul *= 128
	}
	return 0, nil, io.ErrUnexpectedEOF
}

func TestMQTTAction(t *testing.T) { mqttAction(t, false) }

func mqttAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	service := testfixture.Start(t, "1883", []string{"--entrypoint", "sh"}, "eclipse-mosquitto:2.0", "-c",
		"printf 'listener 1883 0.0.0.0\nallow_anonymous true\n' >/tmp/fixture.conf && exec mosquitto -c /tmp/fixture.conf")
	var sub net.Conn
	var reader *bufio.Reader
	testfixture.Wait(t, func() bool {
		conn, err := net.DialTimeout("tcp", service.Addr, 250*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		stream := bufio.NewReader(conn)
		if _, err := conn.Write([]byte("\x10\x13\x00\x04MQTT\x04\x02\x00\x00\x00\x07inspect")); err != nil {
			conn.Close()
			return false
		}
		h, v, err := mqttRead(stream)
		if err != nil || h != 0x20 || !bytes.Equal(v, []byte{0, 0}) {
			conn.Close()
			return false
		}
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		sub, reader = conn, stream
		return true
	})
	defer sub.Close()
	if _, err := sub.Write([]byte("\x82\x11\x00\x23\x00\x0capproved/m04\x01")); err != nil {
		t.Fatal(err)
	}
	if h, v, err := mqttRead(reader); err != nil || h != 0x90 || !bytes.Equal(v, []byte{0, 0x23, 1}) {
		t.Fatal("MQTT subscription failed")
	}

	ln := testfixture.Listen(t)
	dials := testfixture.Proxy(t, ln, service.Addr, func(w io.Writer, r io.Reader) {
		reader := bufio.NewReader(r)
		h, v, err := mqttRead(reader)
		if err != nil || len(v) > 127 {
			return
		}
		if _, err := w.Write(append([]byte{h, byte(len(v))}, v...)); err != nil {
			return
		}
		// Consume the real broker's PUBACK, then close the producer connection.
		_, _, _ = mqttRead(reader)
	})
	b := f.binding("mqtt.publish", "tcp://"+ln.Addr().String())
	b.Resource = "approved/m04"
	f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Payload: textValue("received with QoS 1")}
	f.deniedInOtherWorkspace(b, in)
	f.assertReceipt(b, f.invoke(b, "ack-lost", in), "held")
	f.invoke(b, "ack-lost", in).Want(200)
	assertMQTT := func() {
		t.Helper()
		header, v, err := mqttRead(reader)
		expected := append([]byte{0, 12}, []byte("approved/m04")...)
		if err != nil || header != 0x32 || !bytes.HasPrefix(v, expected) || len(v) < 16 || string(v[16:]) != *in.Payload {
			t.Fatalf("wrong MQTT publish to subscriber: %x %q (%v)", header, v, err)
		}
		if _, err := sub.Write([]byte{0x40, 0x02, v[14], v[15]}); err != nil {
			t.Fatal(err)
		}
	}
	assertMQTT()
	good := f.binding("mqtt.publish", "tcp://"+service.Addr)
	good.Resource = b.Resource
	f.c.Post("/connectors", f.proof(good)).Want(201)
	f.acknowledge(good, "ack-confirmed", in, workflow)
	assertMQTT()
	_ = sub.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := mqttRead(reader); err == nil || dials.Load() != 1 {
		t.Fatal("MQTT retransmitted the unacknowledged application message")
	}
}

func TestAMQPAction(t *testing.T) { amqpAction(t, false) }

func amqpAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	const user, password = "fixture", "amqp-test-password"
	service := testfixture.Start(t, "5672", []string{"--env", "RABBITMQ_DEFAULT_USER=" + user,
		"--env", "RABBITMQ_DEFAULT_PASS=" + password}, "rabbitmq:4.1-alpine")
	var broker *amqp.Connection
	testfixture.Wait(t, func() bool {
		var err error
		broker, err = amqp.Dial("amqp://" + user + ":" + password + "@" + service.Addr + "/%2F")
		return err == nil
	})
	defer broker.Close()
	ch, err := broker.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.ExchangeDeclare("approved", "direct", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.QueueDeclare("inspection", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind("inspection", "approved.route", "approved", false, nil); err != nil {
		t.Fatal(err)
	}
	b := f.binding("amqp.publish", "tcp://"+service.Addr)
	b.Resource, b.Qualifier = "/:approved", "approved.route"
	f.secret(&b, api.DestinationAuth{Type: "basic", Username: user, Password: password})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Payload: textValue("AMQP fixture payload")}
	f.deniedInOtherWorkspace(b, in)
	// Use an empty bucket that stays current across a wall-clock rollover.
	// All of its charges must come from real connector transmissions.
	sqlExec(f.fixture, `UPDATE workspaces SET outbound_per_minute=3 WHERE id=$1`, f.c.Workspace)
	sqlExec(f.fixture, `CREATE FUNCTION fixture_amqp_budget_minute() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.minute := TG_ARGV[0]::timestamptz; RETURN NEW; END $$`)
	sqlExec(f.fixture, `DO $$
		BEGIN EXECUTE format('CREATE TRIGGER fixture_amqp_budget_minute BEFORE INSERT ON workspace_transmission_budget
			FOR EACH ROW EXECUTE FUNCTION fixture_amqp_budget_minute(%L)', date_trunc('minute',clock_timestamp())); END $$`)
	f.acknowledge(b, "confirm", in, workflow)
	consume := func() {
		t.Helper()
		message, ok, err := ch.Get("inspection", true)
		if err != nil || !ok || message.Exchange != "approved" || message.RoutingKey != "approved.route" || string(message.Body) != *in.Payload {
			t.Fatalf("independent AMQP consumer mismatch: ok=%v err=%v", ok, err)
		}
	}
	consume()
	unroutable := f.binding("amqp.publish", b.Target)
	unroutable.Resource, unroutable.Qualifier = b.Resource, "no.route"
	unroutable.SecretID, unroutable.EnvironmentID, unroutable.SecretRevision = b.SecretID, b.EnvironmentID, 1
	f.c.Post("/connectors", f.proof(unroutable)).Want(201)
	f.assertReceipt(unroutable, f.invoke(unroutable, "returned", in), "unroutable")

	ln := testfixture.Listen(t)
	dials := testfixture.Proxy(t, ln, service.Addr, func(w io.Writer, r io.Reader) {
		for {
			var header [7]byte
			if _, err := io.ReadFull(r, header[:]); err != nil {
				return
			}
			size := binary.BigEndian.Uint32(header[3:])
			if size > 256<<10 {
				return
			}
			frame := make([]byte, size+1)
			if _, err := io.ReadFull(r, frame); err != nil {
				return
			}
			if header[0] == 1 && len(frame) >= 5 && bytes.Equal(frame[:4], []byte{0, 60, 0, 80}) {
				return
			}
			if _, err := w.Write(append(header[:], frame...)); err != nil {
				return
			}
		}
	})
	lost := f.binding("amqp.publish", "tcp://"+ln.Addr().String())
	lost.Resource, lost.Qualifier = b.Resource, b.Qualifier
	lost.SecretID, lost.EnvironmentID, lost.SecretRevision = b.SecretID, b.EnvironmentID, 1
	f.c.Post("/connectors", f.proof(lost)).Want(201)
	f.assertReceipt(lost, f.invoke(lost, "ack-lost", in), "held")
	f.invoke(lost, "ack-lost", in).Want(200)
	consume()
	if n := countRows(f.fixture, `SELECT transmissions FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace); n != 3 {
		t.Fatalf("expected the shared budget to record three transmissions, got %d", n)
	}
	if n := countRows(f.fixture, `SELECT count(*) FROM delivery_attempts
		WHERE workspace_id=$1 AND transmission_reserved_at IS NOT NULL`, f.c.Workspace); n != 3 {
		t.Fatalf("expected three AMQP attempt reservations, got %d", n)
	}
	f.invoke(lost, "over-budget", in).Want(429)
	if _, ok, err := ch.Get("inspection", true); err != nil || ok || dials.Load() != 1 {
		t.Fatal("unroutable, repeated, or denied AMQP effect entered the queue")
	}
}

func TestKafkaAction(t *testing.T) { kafkaAction(t, false) }

func kafkaAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	listener := testfixture.Listen(t)
	advertised := listener.Addr().String()
	kafka := testfixture.Start(t, "9092", []string{
		"--env", "KAFKA_NODE_ID=1", "--env", "KAFKA_PROCESS_ROLES=broker,controller",
		"--env", "KAFKA_LISTENERS=EXTERNAL://0.0.0.0:9092,INTERNAL://127.0.0.1:29092,CONTROLLER://127.0.0.1:9093",
		"--env", "KAFKA_ADVERTISED_LISTENERS=EXTERNAL://" + advertised + ",INTERNAL://127.0.0.1:29092",
		"--env", "KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=EXTERNAL:PLAINTEXT,INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT",
		"--env", "KAFKA_INTER_BROKER_LISTENER_NAME=INTERNAL", "--env", "KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER",
		"--env", "KAFKA_CONTROLLER_QUORUM_VOTERS=1@127.0.0.1:9093", "--env", "KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1",
		"--env", "KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1", "--env", "KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1",
		"--env", "KAFKA_AUTO_CREATE_TOPICS_ENABLE=false", "--env", "KAFKA_HEAP_OPTS=-Xms192m -Xmx384m",
	}, "apache/kafka:3.9.1")
	const scripts = "/opt/kafka/bin/"
	const bootstrap = "127.0.0.1:29092"
	const topic = "approved-m04"
	testfixture.Wait(t, func() bool {
		_, err := kafka.Exec(scripts+"kafka-topics.sh", "--bootstrap-server", bootstrap, "--create", "--if-not-exists",
			"--topic", topic, "--replication-factor", "1", "--partitions", "1")
		return err == nil
	})
	// Metadata is reply one. On the second operation consume but withhold
	// Produce response two after the real broker has received the record.
	var connections atomic.Int32
	proxy := testfixture.Proxy(t, listener, kafka.Addr, func(w io.Writer, r io.Reader) {
		// The first known value and the lost-ack value run sequentially.
		drop := connections.Add(1) == 2
		for i := 1; ; i++ {
			var size [4]byte
			if _, err := io.ReadFull(r, size[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(size[:])
			if n < 4 || n > 256<<10 {
				return
			}
			frame := make([]byte, n)
			if _, err := io.ReadFull(r, frame); err != nil {
				return
			}
			if drop && i == 2 {
				return
			}
			if _, err := w.Write(append(size[:], frame...)); err != nil {
				return
			}
		}
	})
	b := f.binding("kafka.produce", "tcp://"+advertised)
	b.Resource = topic
	f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Key: textValue("fixture-key"), Payload: textValue("fixture-record")}
	f.deniedInOtherWorkspace(b, in)
	f.acknowledge(b, "ack", in, workflow)
	lost := api.ConnectorInput{Key: textValue("held-key"), Payload: textValue("held-record")}
	f.assertReceipt(b, f.invoke(b, "lost", lost), "held")
	f.invoke(b, "lost", lost).Want(200)
	other := testfixture.Listen(t)
	unapproved := testfixture.Proxy(t, other, kafka.Addr, testfixture.Copy)
	denied := f.binding("kafka.produce", "tcp://"+other.Addr().String())
	denied.Resource = topic
	f.c.Post("/connectors", f.proof(denied)).Want(201)
	f.assertReceipt(denied, f.invoke(denied, "peer-denied", in), "rejected")
	if proxy.Load() != 2 || unapproved.Load() != 1 {
		t.Fatal("Kafka connected to the advertised peer or retried")
	}
	raw, err := kafka.Exec(scripts+"kafka-console-consumer.sh", "--bootstrap-server", bootstrap, "--topic", topic, "--partition", "0",
		"--from-beginning", "--max-messages", "2", "--timeout-ms", "6000", "--property", "print.key=true", "--property", "key.separator=|")
	if err != nil || !bytes.Contains(raw, []byte("fixture-key|fixture-record\nheld-key|held-record\n")) {
		t.Fatalf("independent Kafka consumer did not observe the recorded keys/values: %v %q", err, raw)
	}
}
