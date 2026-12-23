package smtpserver

import (
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

type cappedListener struct {
	net.Listener
	mu    sync.Mutex
	conns map[*cappedConn]struct{}
}

type cappedConn struct {
	net.Conn
	listener *cappedListener
	deadline time.Time
}

func (l *cappedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err //nolint:wrapcheck // The SMTP server checks net.Error directly to retry temporary failures.
		}

		if accepted := l.admit(conn); accepted != nil {
			return accepted, nil
		}

		// Write the transient failure before closing the excess connection.
		_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = io.WriteString(conn, "421 4.3.2 Too many connections. Try again later.\r\n")
		_ = conn.Close()
	}
}

func (c *cappedConn) Close() error {
	c.listener.mu.Lock()
	delete(c.listener.conns, c)
	c.listener.mu.Unlock()

	if err := c.Conn.Close(); err != nil {
		return fmt.Errorf("close smtp connection: %w", err)
	}

	return nil
}

func (c *cappedConn) SetReadDeadline(deadline time.Time) error {
	if err := c.Conn.SetReadDeadline(c.capDeadline(deadline)); err != nil {
		return fmt.Errorf("set smtp read deadline: %w", err)
	}

	return nil
}

func (c *cappedConn) SetWriteDeadline(deadline time.Time) error {
	if err := c.Conn.SetWriteDeadline(c.capDeadline(deadline)); err != nil {
		return fmt.Errorf("set smtp write deadline: %w", err)
	}

	return nil
}

func (l *cappedListener) admit(conn net.Conn) *cappedConn {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.conns) >= maxConnections {
		return nil
	}

	accepted := &cappedConn{Conn: conn, listener: l, deadline: time.Now().Add(connectionLifetime)}
	l.conns[accepted] = struct{}{}

	return accepted
}

func (l *cappedListener) closeConnections() {
	l.mu.Lock()
	defer l.mu.Unlock()

	for conn := range l.conns {
		_ = conn.Conn.Close()
	}
}

func (c *cappedConn) capDeadline(deadline time.Time) time.Time {
	if deadline.IsZero() || deadline.After(c.deadline) {
		return c.deadline
	}

	return deadline
}
