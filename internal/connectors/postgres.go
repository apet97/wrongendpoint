package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var pgIdentifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func PostgresAction(parsedConfig func() pgconn.Config) Driver {
	return Driver{
		ConnectorAction: Required(Action("postgres.insert", "PostgreSQL insert", "PostgreSQL completed the implicit transaction with one inserted row.", NonemptyPayload("JSON value for the approved column", MaxPayload))),
		ValidateBinding: func(b Binding, p *outbound.Policy) bool {
			names := strings.Split(b.Qualifier, ".")
			if !Stream(b, p) || !pgIdentifier.MatchString(b.Resource) || len(names) != 3 {
				return false
			}
			for _, name := range names {
				if !pgIdentifier.MatchString(name) || strings.HasPrefix(name, "pg_") || name == "information_schema" {
					return false
				}
			}
			return true
		},
		CheckCredential: BasicRequired,
		Prepare: func(b Binding, in api.ConnectorInput) (Send, error) {
			value := []byte(Text(in.Payload))
			if !json.Valid(value) {
				return nil, ErrInput
			}
			names := strings.Split(b.Qualifier, ".")
			statement := "INSERT INTO " + pgx.Identifier(names[:2]).Sanitize() + " (" + pgx.Identifier(names[2:]).Sanitize() + ") VALUES ($1::jsonb)"
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) Status {
				return pgInsert(ctx, c, b, a, statement, value, parsedConfig())
			}, nil
		},
	}
}

func pgInsert(ctx context.Context, client *outbound.Client, b Binding, a *api.DestinationAuth, statement string, value []byte, cfg pgconn.Config) Status {
	// pgconn requires an already initialized config. Start with the
	// installation's parsed config to retain that initialization and the
	// protocol constructors. Select every connection setting explicitly.
	u, _ := url.Parse(b.Target)
	cfg.Host = b.Addr().Unmap().String()
	cfg.Port, _ = outbound.URLPort(u)
	cfg.Database, cfg.User, cfg.Password = b.Resource, a.Username, a.Password
	cfg.ConnectTimeout = 0
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		if host != cfg.Host {
			return nil, errors.New("unapproved PostgreSQL host")
		}
		return []string{host}, nil
	}
	cfg.RuntimeParams = map[string]string{"statement_timeout": "7000", "lock_timeout": "5000", "search_path": "pg_catalog"}
	cfg.MaxProtocolMessageBodyLen = 64 << 10
	cfg.Fallbacks = nil
	cfg.KerberosSrvName, cfg.KerberosSpn = "", ""
	cfg.AfterNetConnect, cfg.ValidateConnect, cfg.AfterConnect = nil, nil, nil
	cfg.OnNotice, cfg.OnNotification, cfg.OAuthTokenProvider = nil, nil, nil
	cfg.MinProtocolVersion, cfg.MaxProtocolVersion = "3.0", "3.0"
	cfg.ChannelBinding, cfg.RequireAuth = "prefer", "scram-sha-256"
	cfg.SSLCertMode, cfg.SSLNegotiation = "disable", "postgres"
	cfg.TLSConfig = nil
	if u.Scheme == "tls" {
		cfg.TLSConfig = outbound.ConnectorTLS(u.Hostname())
	}
	var used atomic.Bool
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if !used.CompareAndSwap(false, true) {
			return nil, errors.New("secondary PostgreSQL connections are disabled")
		}
		return client.OpenStream(ctx, b.Target, b.Addr(), false)
	}
	pg, err := pgconn.ConnectConfig(ctx, &cfg)
	if err != nil {
		return Rejected
	}
	defer pg.Conn().Close()
	tag, err := pg.ExecParams(ctx, statement, [][]byte{value}, []uint32{3802}, nil, nil).Close()
	if err != nil || tag.RowsAffected() != 1 {
		return Ambiguous
	}
	return Acknowledged
}
