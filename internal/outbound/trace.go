package outbound

import (
	"context"
	"net/http/httptrace"
)

func withConnTrace(ctx context.Context, remote *string) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				*remote = info.Conn.RemoteAddr().String()
			}
		},
	})
}
