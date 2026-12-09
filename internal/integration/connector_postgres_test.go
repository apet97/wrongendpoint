package integration

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"testing"

	"github.com/apet97/wrongendpoint/internal/connectors/testfixture"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func TestPostgresAction(t *testing.T) { postgresAction(t, false) }

func postgresAction(t *testing.T, workflow bool) {
	f := connectorTest(t)
	const database = "connector_customer"
	const password = "connector-test-password"
	customer := testfixture.Start(t, "5432", []string{
		"--env", "POSTGRES_DB=" + database, "--env", "POSTGRES_PASSWORD=" + password,
		"--env", "POSTGRES_HOST_AUTH_METHOD=scram-sha-256",
	}, "postgres:18.6", "postgres", "-c", "ssl=off")
	dsn := "postgres://postgres:" + password + "@" + customer.Addr + "/" + database + "?sslmode=disable&connect_timeout=1"
	var pg *pgx.Conn
	testfixture.Wait(t, func() bool {
		var err error
		pg, err = pgx.Connect(t.Context(), dsn)
		return err == nil
	})
	defer pg.Close(context.Background())
	if _, err := pg.Exec(t.Context(), `CREATE TABLE public.requests (body jsonb NOT NULL);
		CREATE ROLE connector_writer LOGIN PASSWORD 'fixture-writer-password';
		GRANT CONNECT ON DATABASE connector_customer TO connector_writer;
		GRANT INSERT ON public.requests TO connector_writer;`); err != nil {
		t.Fatal(err)
	}
	b := f.binding("postgres.insert", "tcp://"+customer.Addr)
	b.Resource, b.Qualifier = database, "public.requests.body"
	f.secret(&b, api.DestinationAuth{Type: "basic", Username: "connector_writer", Password: "fixture-writer-password"})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	input := api.ConnectorInput{Payload: textValue(`{"name":"'); DROP TABLE public.requests; --","n":1}`)}
	// Set these after the platform pool and independent reader have started.
	// The connector must authenticate using only its enrolled settings.
	t.Setenv("PGSERVICE", "missing-connector-service")
	t.Setenv("PGSERVICEFILE", "/dev/null")
	t.Setenv("PGHOST", "wrong.invalid")
	t.Setenv("PGUSER", "wrong-user")
	t.Setenv("PGPASSWORD", "wrong-password")
	t.Setenv("PGOPTIONS", "-c statement_timeout=1")
	f.acknowledge(b, "ordinary", input, workflow)
	var matched bool
	if err := pg.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM public.requests WHERE body=$1::jsonb)`, *input.Payload).Scan(&matched); err != nil || !matched {
		t.Fatalf("independent reader did not observe the parameterized insert: %v", err)
	}
	f.invoke(b, "arbitrary-sql", api.ConnectorInput{Payload: textValue("SELECT 1")}).Want(422)
	f.deniedInOtherWorkspace(b, input)
	platform, _ := url.Parse(f.env.DBURL)
	disallowed := b
	disallowed.ID = f.binding(b.Action, b.Target).ID
	disallowed.Target = "tcp://" + platform.Host
	f.c.Post("/connectors", f.proof(disallowed)).Want(409)
	disallowed.Target = "tcp://" + net.JoinHostPort(platform.Hostname(), "0"+platform.Port())
	f.c.Post("/connectors", f.proof(disallowed)).Want(409)
	f.invoke(disallowed, "protected-peer", input).Want(404)
	if countRows(f.fixture, `SELECT count(*) FROM deliveries WHERE connector_id=$1`, disallowed.ID) != 0 {
		t.Fatal("protected platform peer acquired a transmission")
	}

	// PostgreSQL sends ReadyForQuery after committing the implicit extended
	// query transaction. Withhold both the insert result and this boundary.
	ln := testfixture.Listen(t)
	dials := testfixture.Proxy(t, ln, customer.Addr, func(w io.Writer, r io.Reader) {
		insertSeen := false
		for {
			var h [5]byte
			if _, err := io.ReadFull(r, h[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(h[1:])
			if n < 4 || n > 64<<10 {
				return
			}
			body := make([]byte, n-4)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			if h[0] == 'C' {
				insertSeen = true
			}
			if insertSeen {
				if h[0] == 'Z' {
					return
				}
				continue
			}
			if _, err := w.Write(append(h[:], body...)); err != nil {
				return
			}
		}
	})
	dropped := f.binding("postgres.insert", "tcp://"+ln.Addr().String())
	dropped.Resource, dropped.Qualifier = b.Resource, b.Qualifier
	dropped.SecretID, dropped.EnvironmentID, dropped.SecretRevision = b.SecretID, b.EnvironmentID, 1
	f.c.Post("/connectors", f.proof(dropped)).Want(201)
	input.Payload = textValue(`{"name":"committed with lost acknowledgement","n":2}`)
	r := f.invoke(dropped, "lost-pg", input)
	f.assertReceipt(dropped, r, "held")
	f.invoke(dropped, "lost-pg", input).Want(200)
	var rows int
	if err := pg.QueryRow(t.Context(), `SELECT count(*) FROM public.requests`).Scan(&rows); err != nil || rows != 2 || dials.Load() != 1 {
		t.Fatalf("expected two independent rows and one connection for the lost result, got rows=%d dials=%d err=%v", rows, dials.Load(), err)
	}
}
