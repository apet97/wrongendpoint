package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/connectors/testfixture"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestS3Action(t *testing.T) { s3Action(t, false) }

func s3Action(t *testing.T, workflow bool) {
	f := connectorTest(t)
	const access = "FIXTUREACCESS"
	const secret = "fixture-storage-secret"
	service := testfixture.Start(t, "9000", []string{"--env", "RUSTFS_ACCESS_KEY=" + access, "--env", "RUSTFS_SECRET_KEY=" + secret},
		"rustfs/rustfs:1.0.3-glibc", "/data")
	target := "http://" + service.Addr
	testfixture.Wait(t, func() bool {
		_, err := testfixture.Run(t, "curl", "--noproxy", "*", "--silent", "--fail", "--max-time", "1", target+"/health")
		return err == nil
	})
	const bucket = "fixture-bucket"
	curl := func(method, path string) ([]byte, error) {
		args := []string{"--noproxy", "*", "--silent", "--fail-with-body", "--max-time", "5", "--aws-sigv4", "aws:amz:us-east-1:s3",
			"--user", access + ":" + secret, "-H", "x-amz-content-sha256: " + connectors.Digest(""), "-X", method}
		if method == "PUT" {
			args = append(args, "--data-binary", "")
		}
		return testfixture.Run(t, "curl", append(args, target+"/"+path)...)
	}
	var createFailure []byte
	testfixture.Wait(t, func() bool {
		out, err := curl("PUT", bucket)
		createFailure = out
		return err == nil || !bytes.Contains(out, []byte("Service not ready"))
	})
	if len(createFailure) != 0 {
		t.Fatalf("independent S3 bucket creation: %s", createFailure)
	}
	b := f.binding("s3.put", target)
	b.Resource, b.Qualifier, b.Region = bucket, "approved/", "us-east-1"
	t.Setenv("AWS_ACCESS_KEY_ID", access)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secret)
	f.c.Post("/connectors", f.proof(b)).Want(409)
	f.secret(&b, api.DestinationAuth{Type: "basic", Username: access, Password: secret})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	key := "approved/exact.bin"
	value := []byte{0, 0xff, 0xab, 'W', 'E', '\r', '\n'}
	input := api.ConnectorInput{ObjectKey: &key, DataBase64: textValue(base64.StdEncoding.EncodeToString(value))}
	f.acknowledge(b, "put", input, workflow)
	out, err := curl("GET", bucket+"/"+key)
	if err != nil || !bytes.Equal(out, value) {
		t.Fatalf("S3 independent readback differs: %x (%v)", out, err)
	}
	for _, invalid := range []string{"unapproved/extra.bin", "approved/../escaped.bin", "approved/%2E/extra.bin"} {
		bad := input
		bad.ObjectKey = &invalid
		f.invoke(b, "invalid:"+invalid, bad).Want(422)
	}
	changed := spec(b, input)
	changed.Version++
	c := *f.c
	c.Headers = map[string]string{"Idempotency-Key": "changed"}
	c.Post(invocations(b), changed).Want(422)
	c.Post(invocations(b), map[string]any{"action": b.Action, "version": b.Version, "input": map[string]string{
		"object_key": "approved/extra.bin", "data_base64": *input.DataBase64, "bucket": "another-bucket",
	}}).Want(422)
	f.deniedInOtherWorkspace(b, input)
	objects, err := curl("GET", bucket)
	if err != nil || bytes.Count(objects, []byte("<Key>")) != 1 {
		t.Fatalf("denied action wrote additional objects: %v", err)
	}
	empty := api.ConnectorInput{ObjectKey: textValue("approved/empty.bin"), DataBase64: textValue("")}
	f.assertReceipt(b, f.invoke(b, "empty-object", empty), "acknowledged")
	if data, err := curl("GET", bucket+"/approved/empty.bin"); err != nil || len(data) != 0 {
		t.Fatalf("independent readback of an empty S3 object failed: %v", err)
	}

}

type relayMessage struct {
	from, to, subject string
	data              []byte
	err               error
}

func receiveMail(conn net.Conn, loseAck bool, afterData func(net.Conn)) (m relayMessage) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	c := textproto.NewConn(conn)
	reply := func(s string) { _ = c.PrintfLine("%s", s) }
	reply("220 fixture ESMTP")
	want := []string{"EHLO wrongendpoint", "MAIL FROM:", "RCPT TO:", "DATA"}
	for i, prefix := range want {
		line, err := c.ReadLine()
		if err != nil {
			m.err = err
			return
		}
		if !strings.HasPrefix(line, prefix) {
			m.err = io.ErrUnexpectedEOF
			return
		}
		switch i {
		case 1:
			m.from = strings.TrimPrefix(line, prefix)
		case 2:
			m.to = strings.TrimPrefix(line, prefix)
		}
		if i == 3 {
			reply("354 End with dot")
		} else {
			reply("250 fixture OK")
		}
	}
	data, err := c.ReadDotBytes()
	if err != nil {
		m.err = err
		return
	}
	decoded, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		m.err = err
		return
	}
	m.subject = decoded.Header.Get("Subject")
	m.data, m.err = io.ReadAll(base64.NewDecoder(base64.StdEncoding, decoded.Body))
	if afterData != nil {
		afterData(conn)
	}
	if !loseAck {
		reply("250 accepted into relay spool")
	}
	return
}

func TestSMTPAction(t *testing.T) { smtpAction(t, false) }

func smtpAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	ln := testfixture.Listen(t)
	var sends atomic.Int32
	observed := make(chan relayMessage, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			drop := sends.Add(1) == 2
			go func() { observed <- receiveMail(conn, drop, nil) }()
		}
	}()
	b := f.binding("smtp.send", "tcp://"+ln.Addr().String())
	b.Resource, b.Qualifier = "recipient@example.test", "sender@example.test"
	f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Payload: textValue("fixture body\r\n.\r\nlast line"), Subject: textValue("Fixture subject")}
	f.deniedInOtherWorkspace(b, in)
	f.acknowledge(b, "ok", in, workflow)
	f.assertReceipt(b, f.invoke(b, "lost", in), "held")
	f.invoke(b, "lost", in).Want(200)
	for range 2 {
		select {
		case m := <-observed:
			if m.err != nil || m.from != "<"+b.Qualifier+">" || m.to != "<"+b.Resource+">" ||
				m.subject != *in.Subject || !bytes.Equal(m.data, []byte(*in.Payload)) {
				t.Fatalf("SMTP envelope or message mismatch: %+v", m)
			}
		case <-time.After(time.Second):
			t.Fatal("missing SMTP receiver effect")
		}
	}
	if sends.Load() != 2 {
		t.Fatal("SMTP connected again after lost DATA acknowledgement")
	}
	in.Subject = textValue("inject\r\nBcc: unauthorized@example.test")
	f.invoke(b, "invalid", in).Want(422)
}

func TestSMTPActionAcknowledgementDeadline(t *testing.T) {
	f := connectorTest(t)
	ln := testfixture.Listen(t)
	accepted := make(chan time.Time, 1)
	disconnected := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		receiveMail(conn, true, func(conn net.Conn) {
			accepted <- time.Now()
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			var byteFromSender [1]byte
			_, err := conn.Read(byteFromSender[:])
			disconnected <- err
		})
	}()
	b := f.binding("smtp.send", "tcp://"+ln.Addr().String())
	b.Resource, b.Qualifier = "recipient@example.test", "sender@example.test"
	f.c.Post("/connectors", f.proof(b)).Want(201)
	started := time.Now()
	r := f.invoke(b, "stalled-ack", api.ConnectorInput{Payload: textValue("stalled acknowledgement"), Subject: textValue("Fixture")})
	elapsed := time.Since(started)
	f.assertReceipt(b, r, "held")
	select {
	case <-accepted:
	default:
		t.Fatal("relay never accepted DATA")
	}
	select {
	case err := <-disconnected:
		if err != io.EOF {
			t.Fatalf("relay did not observe the sender close the stream: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("wire socket outlived the invocation")
	}
	if elapsed < 7*time.Second || elapsed >= 10*time.Second {
		t.Fatalf("invocation duration %s does not match the eight-second wire bound", elapsed)
	}
}

func TestSlackAction(t *testing.T) { slackAction(t, false) }

func slackAction(t *testing.T, workflow bool) {
	chatAction(t, "slack", `{"mrkdwn":false,"text":"fixture message"}`, 200, workflow)
}
func TestPumbleAction(t *testing.T) { pumbleAction(t, false) }

func pumbleAction(t *testing.T, workflow bool) {
	chatAction(t, "pumble", `{"text":"fixture message"}`, 200, workflow)
}
func TestTeamsAction(t *testing.T) { teamsAction(t, false) }

func teamsAction(t *testing.T, workflow bool) {
	chatAction(t, "teams", `{"attachments":[{"content":{"body":[{"text":"fixture message","type":"TextBlock","wrap":true}],"type":"AdaptiveCard","version":"1.2"},"contentType":"application/vnd.microsoft.card.adaptive"}],"type":"message"}`, 202, workflow)
}
func TestDiscordAction(t *testing.T) { discordAction(t, false) }

func discordAction(t *testing.T, workflow bool) {
	chatAction(t, "discord", `{"allowed_mentions":{"parse":[]},"content":"fixture message"}`, 204, workflow)
}

func chatAction(t *testing.T, service, want string, status int, workflow bool) {
	t.Helper()
	f := connectorTest(t)
	const hidden = "fixture-credential-in-callback"
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		if r.URL.Path != "/"+hidden || r.URL.Query().Get("sig") != hidden || r.Method != "POST" {
			t.Error("wrong collaboration callback")
		}
		var body []byte
		if service == "pumble" {
			if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
				t.Error("bad Pumble form encoding")
			}
			body = []byte(r.PostForm.Get("payload"))
		} else {
			if r.Header.Get("Content-Type") != "application/json" {
				t.Error("bad webhook media type")
			}
			body, _ = io.ReadAll(r.Body)
		}
		if !json.Valid(body) || string(body) != want {
			t.Errorf("%s message format was %s", service, body)
		}
		w.Header().Set("X-Echo", hidden)
		w.WriteHeader(status)
		if status != 204 {
			_, _ = io.WriteString(w, hidden)
		}
	}))
	defer sink.Close()
	b := f.binding(service+".webhook", sink.URL)
	b.Resource = "approved-channel"
	callback := sink.URL + "/" + hidden + "?sig=" + hidden
	b.TargetDigest = connectors.Digest(callback)
	f.secret(&b, api.DestinationAuth{Type: "bearer", Token: callback})
	row := f.c.Post("/connectors", f.proof(b)).Want(201)
	in := api.ConnectorInput{Payload: textValue("fixture message")}
	f.deniedInOtherWorkspace(b, in)
	var invocation []byte
	if workflow {
		f.acknowledge(b, "chat-post", in, true)
	} else {
		r := f.invoke(b, "chat-post", in)
		f.assertReceipt(b, r, "acknowledged")
		invocation = r.Raw
	}
	for _, raw := range [][]byte{invocation, row.Raw, f.c.Get(invocations(b)).Want(200).Raw} {
		if bytes.Contains(raw, []byte(hidden)) {
			t.Fatal("callback credential leaked")
		}
	}
	f.c.Post("/environment-secrets/"+b.SecretID+"/rotate", map[string]any{
		"revision": 1, "auth": api.DestinationAuth{Type: "bearer", Token: sink.URL + "/changed"},
	}).Want(200)
	f.invoke(b, "credential-changed", in).Want(409)
	if sends.Load() != 1 {
		t.Fatal("denied collaboration action reached the receiver")
	}
}
