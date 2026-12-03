package outbound

import (
	"context"
	"net/http/httptrace"
)

// withConnTrace records the remote address of the connection used for a request.
func withConnTrace(ctx context.Context, remote *string) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				*remote = info.Conn.RemoteAddr().String()
			}
		},
	})
}
