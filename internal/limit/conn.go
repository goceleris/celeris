package limit

import (
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

// Conn is a net.Conn that gives its limiter slot back when it is closed, once,
// however many times Close is called. A hijacked connection and every
// connection the std engine accepts are wrapped in one, so the slot is held
// until the user (or net/http) closes the connection.
type Conn struct {
	net.Conn
	l        *Limiter
	released atomic.Bool
}

// WrapConn returns c wrapped so that closing it releases a slot of l. With a
// nil l it returns c unchanged: a server with no limit hands out the same
// connection types as before. The caller holds the slot.
func WrapConn(c net.Conn, l *Limiter) net.Conn {
	if l == nil || c == nil {
		return c
	}
	return &Conn{Conn: c, l: l}
}

// Close closes the connection and releases its slot, the first time only.
func (c *Conn) Close() error {
	err := c.Conn.Close()
	if c.released.CompareAndSwap(false, true) {
		c.l.Release()
	}
	return err
}

// NetConn returns the connection that is wrapped, the real *net.TCPConn on
// every engine (as tls.Conn.NetConn returns the connection under TLS). Code that
// needs the concrete type, a type assertion to *net.TCPConn, reaches it here:
//
//	if nc, ok := c.(interface{ NetConn() net.Conn }); ok {
//		c = nc.NetConn()
//	}
//
// Closing the connection it returns does not give the slot back: Close the
// wrapper for that.
func (c *Conn) NetConn() net.Conn { return c.Conn }

// CloseWrite forwards to the wrapped connection (net/http half-closes before
// it closes a connection it is done with).
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errNoSupport
}

// CloseRead forwards to the wrapped connection.
func (c *Conn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return errNoSupport
}

// ReadFrom forwards to the wrapped connection, so a file response still goes
// out through sendfile when the wrapped connection supports it.
func (c *Conn) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := c.Conn.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{c.Conn}, r)
}

// WriteTo forwards to the wrapped connection, so io.Copy from it keeps the
// kernel's splice path where the wrapped connection has one.
func (c *Conn) WriteTo(w io.Writer) (int64, error) {
	if wt, ok := c.Conn.(io.WriterTo); ok {
		return wt.WriteTo(w)
	}
	return io.Copy(w, struct{ io.Reader }{c.Conn})
}

// File forwards to the wrapped connection (a *net.TCPConn returns a duplicate
// of its descriptor). Closing that file does not close the connection or give
// the slot back.
func (c *Conn) File() (*os.File, error) {
	if f, ok := c.Conn.(interface{ File() (*os.File, error) }); ok {
		return f.File()
	}
	return nil, errNoSupport
}

// SetReadBuffer forwards to the wrapped connection.
func (c *Conn) SetReadBuffer(bytes int) error {
	if k, ok := c.Conn.(interface{ SetReadBuffer(int) error }); ok {
		return k.SetReadBuffer(bytes)
	}
	return errNoSupport
}

// SetWriteBuffer forwards to the wrapped connection.
func (c *Conn) SetWriteBuffer(bytes int) error {
	if k, ok := c.Conn.(interface{ SetWriteBuffer(int) error }); ok {
		return k.SetWriteBuffer(bytes)
	}
	return errNoSupport
}

// SetKeepAliveConfig forwards to the wrapped connection.
func (c *Conn) SetKeepAliveConfig(config net.KeepAliveConfig) error {
	if k, ok := c.Conn.(interface {
		SetKeepAliveConfig(net.KeepAliveConfig) error
	}); ok {
		return k.SetKeepAliveConfig(config)
	}
	return errNoSupport
}

// MultipathTCP forwards to the wrapped connection.
func (c *Conn) MultipathTCP() (bool, error) {
	if k, ok := c.Conn.(interface{ MultipathTCP() (bool, error) }); ok {
		return k.MultipathTCP()
	}
	return false, errNoSupport
}

// SetKeepAlive forwards to the wrapped connection.
func (c *Conn) SetKeepAlive(on bool) error {
	if k, ok := c.Conn.(interface{ SetKeepAlive(bool) error }); ok {
		return k.SetKeepAlive(on)
	}
	return errNoSupport
}

// SetKeepAlivePeriod forwards to the wrapped connection.
func (c *Conn) SetKeepAlivePeriod(d time.Duration) error {
	if k, ok := c.Conn.(interface{ SetKeepAlivePeriod(time.Duration) error }); ok {
		return k.SetKeepAlivePeriod(d)
	}
	return errNoSupport
}

// SetLinger forwards to the wrapped connection.
func (c *Conn) SetLinger(sec int) error {
	if k, ok := c.Conn.(interface{ SetLinger(int) error }); ok {
		return k.SetLinger(sec)
	}
	return errNoSupport
}

// SetNoDelay forwards to the wrapped connection.
func (c *Conn) SetNoDelay(on bool) error {
	if k, ok := c.Conn.(interface{ SetNoDelay(bool) error }); ok {
		return k.SetNoDelay(on)
	}
	return errNoSupport
}

// SyscallConn forwards to the wrapped connection.
func (c *Conn) SyscallConn() (syscall.RawConn, error) {
	if s, ok := c.Conn.(syscall.Conn); ok {
		return s.SyscallConn()
	}
	return nil, errNoSupport
}

type noSupportError struct{}

func (noSupportError) Error() string { return "limit: the wrapped connection does not support this" }

var errNoSupport error = noSupportError{}
