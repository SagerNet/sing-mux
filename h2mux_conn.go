package mux

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/baderror"
	M "github.com/sagernet/sing/common/metadata"
)

type httpConn struct {
	reader io.Reader
	writer io.Writer
}

type httpRequestBody struct {
	*io.PipeReader
	onClose context.CancelFunc
}

func (b *httpRequestBody) Close() error {
	err := b.PipeReader.Close()
	b.onClose()
	return err
}

type httpClientConn struct {
	httpConn
	create chan struct{}
	err    error
	ctx    context.Context
	cancel context.CancelFunc
	access sync.Mutex
	closed bool
}

func (c *httpClientConn) setup(reader io.Reader, err error) {
	c.access.Lock()
	closed := c.closed
	if closed {
		c.err = net.ErrClosed
	} else {
		c.reader = reader
		c.err = err
	}
	close(c.create)
	c.access.Unlock()
	if closed {
		common.Close(reader)
	}
}

func (c *httpClientConn) Read(b []byte) (n int, err error) {
	<-c.create
	if c.err != nil {
		return 0, baderror.WrapH2(c.err)
	}
	return c.httpConn.Read(b)
}

func (c *httpClientConn) NotifyClose(callback func()) {
	context.AfterFunc(c.ctx, callback)
}

func (c *httpConn) Read(b []byte) (n int, err error) {
	n, err = c.reader.Read(b)
	return n, baderror.WrapH2(err)
}

func (c *httpConn) Write(b []byte) (n int, err error) {
	n, err = c.writer.Write(b)
	return n, baderror.WrapH2(err)
}

func (c *httpConn) Close() error {
	return common.Close(c.reader, c.writer)
}

func (c *httpClientConn) Close() error {
	c.access.Lock()
	if c.closed {
		c.access.Unlock()
		return net.ErrClosed
	}
	c.closed = true
	c.access.Unlock()
	c.cancel()
	return c.httpConn.Close()
}

func (c *httpClientConn) CloseWrite() error {
	return common.Close(c.writer)
}

func (c *httpConn) LocalAddr() net.Addr {
	return M.Socksaddr{}
}

func (c *httpConn) RemoteAddr() net.Addr {
	return M.Socksaddr{}
}

func (c *httpConn) SetDeadline(t time.Time) error {
	return os.ErrInvalid
}

func (c *httpConn) SetReadDeadline(t time.Time) error {
	return os.ErrInvalid
}

func (c *httpConn) SetWriteDeadline(t time.Time) error {
	return os.ErrInvalid
}

func (c *httpConn) NeedAdditionalReadDeadline() bool {
	return true
}
