package netutil

import "net"

// GuardConnection checks live authority before writing and before disclosing
// received bytes. A withdrawn connection is closed rather than pooled.
func GuardConnection(conn net.Conn, check func() error) net.Conn {
	return authorityConn{Conn: conn, check: check}
}

type authorityConn struct {
	net.Conn
	check func() error
}

func (c authorityConn) Read(p []byte) (int, error) {
	if err := c.check(); err != nil {
		_ = c.Conn.Close()
		return 0, err
	}
	n, err := c.Conn.Read(p)
	if check := c.check(); check != nil {
		_ = c.Conn.Close()
		clear(p[:n])
		return 0, check
	}
	return n, err
}

func (c authorityConn) Write(p []byte) (int, error) {
	if err := c.check(); err != nil {
		_ = c.Conn.Close()
		return 0, err
	}
	return c.Conn.Write(p)
}

// GuardListener applies the same authority check to physical response writes.
func GuardListener(listener net.Listener, check func() error) net.Listener {
	return authorityListener{Listener: listener, check: check}
}

type authorityListener struct {
	net.Listener
	check func() error
}

func (l authorityListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return GuardConnection(conn, l.check), nil
}
