package apptest

import (
	"bytes"
	"io"
	"net"
	"strings"
	"time"
)

// SlowConn is a connection whose peer sends its data a kilobyte at a time and then closes it. It records what is written
// to it and the largest buffer a read was given, which is the memory its reader has set aside for data still to come.
// One goroutine reads it, and Written and MaxRead are for when that one is done.
type SlowConn struct {
	data    *strings.Reader
	written bytes.Buffer
	maxRead int
}

// NewSlowConn returns a connection whose peer sends data.
func NewSlowConn(data string) *SlowConn { return &SlowConn{data: strings.NewReader(data)} }

// Read implements net.Conn.
func (c *SlowConn) Read(p []byte) (int, error) {
	c.maxRead = max(c.maxRead, len(p))
	return io.LimitReader(c.data, 1<<10).Read(p) //nolint:wrapcheck // the end of the data, as a connection reports it
}

// Write implements net.Conn.
func (c *SlowConn) Write(p []byte) (int, error) { return c.written.Write(p) } //nolint:wrapcheck // never fails

// MaxRead returns the size of the largest buffer a read was given.
func (c *SlowConn) MaxRead() int { return c.maxRead }

// Written returns what was written to the connection.
func (c *SlowConn) Written() string { return c.written.String() }

// Close implements net.Conn.
func (*SlowConn) Close() error { return nil }

// LocalAddr implements net.Conn.
func (*SlowConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// RemoteAddr implements net.Conn.
func (c *SlowConn) RemoteAddr() net.Addr { return c.LocalAddr() }

// SetDeadline implements net.Conn.
func (*SlowConn) SetDeadline(time.Time) error { return nil }

// SetReadDeadline implements net.Conn.
func (*SlowConn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline implements net.Conn.
func (*SlowConn) SetWriteDeadline(time.Time) error { return nil }
