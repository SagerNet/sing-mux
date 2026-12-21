package mux

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"

	"golang.org/x/net/http2"
)

const idleTimeout = 30 * time.Second

var _ abstractSession = (*h2MuxServerSession)(nil)

type h2MuxServerSession struct {
	server    http2.Server
	active    atomic.Int32
	conn      net.Conn
	inbound   chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newH2MuxServer(conn net.Conn) *h2MuxServerSession {
	session := &h2MuxServerSession{
		conn:    conn,
		inbound: make(chan net.Conn),
		done:    make(chan struct{}),
		server: http2.Server{
			IdleTimeout:                  idleTimeout,
			MaxReadFrameSize:             buf.BufferSize,
			MaxConcurrentStreams:         1024,
			MaxUploadBufferPerConnection: 16 << 20,
		},
	}
	go func() {
		session.server.ServeConn(conn, &http2.ServeConnOpts{
			Handler: session,
		})
		_ = session.Close()
	}()
	return session
}

func (s *h2MuxServerSession) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	s.active.Add(1)
	defer s.active.Add(-1)
	writer.WriteHeader(http.StatusOK)
	conn := newHTTP2Wrapper(request, writer)
	if err := conn.controller.Flush(); err != nil {
		conn.Close()
		return
	}
	select {
	case s.inbound <- conn:
	case <-s.done:
		_ = conn.Close()
		return
	}
	select {
	case <-conn.done:
	case <-s.done:
		_ = conn.Close()
	}
}

func (s *h2MuxServerSession) Open() (net.Conn, error) {
	return nil, os.ErrInvalid
}

func (s *h2MuxServerSession) Accept() (net.Conn, error) {
	select {
	case conn := <-s.inbound:
		return conn, nil
	case <-s.done:
		return nil, os.ErrClosed
	}
}

func (s *h2MuxServerSession) NumStreams() int {
	return int(s.active.Load())
}

func (s *h2MuxServerSession) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
	})
	return s.conn.Close()
}

func (s *h2MuxServerSession) IsClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *h2MuxServerSession) CanTakeNewRequest() bool {
	return false
}

type h2MuxConnWrapper struct {
	N.ExtendedConn
	ctx        context.Context
	controller *http.ResponseController
	access     sync.Mutex
	closed     bool
	closeOnce  sync.Once
	done       chan struct{}
}

func newHTTP2Wrapper(request *http.Request, writer http.ResponseWriter) *h2MuxConnWrapper {
	return &h2MuxConnWrapper{
		ExtendedConn: bufio.NewExtendedConn(&httpConn{reader: request.Body, writer: writer}),
		ctx:          request.Context(),
		controller:   http.NewResponseController(writer),
		done:         make(chan struct{}),
	}
}

func (w *h2MuxConnWrapper) NotifyClose(callback func()) {
	context.AfterFunc(w.ctx, callback)
}

func (w *h2MuxConnWrapper) Write(p []byte) (n int, err error) {
	w.access.Lock()
	defer w.access.Unlock()
	if w.closed {
		return 0, net.ErrClosed
	}
	n, err = w.ExtendedConn.Write(p)
	if err == nil {
		err = w.controller.Flush()
	}
	return
}

func (w *h2MuxConnWrapper) WriteBuffer(buffer *buf.Buffer) error {
	w.access.Lock()
	defer w.access.Unlock()
	if w.closed {
		buffer.Release()
		return net.ErrClosed
	}
	err := w.ExtendedConn.WriteBuffer(buffer)
	if err == nil {
		err = w.controller.Flush()
	}
	return err
}

func (w *h2MuxConnWrapper) Close() error {
	var err error
	w.closeOnce.Do(func() {
		if !w.access.TryLock() {
			err = w.controller.SetWriteDeadline(time.Now())
			w.access.Lock()
		}
		w.closed = true
		w.access.Unlock()
		err = E.Errors(err, w.ExtendedConn.Close())
		close(w.done)
	})
	return err
}

func (w *h2MuxConnWrapper) Upstream() any {
	return w.ExtendedConn
}

var _ abstractSession = (*h2MuxClientSession)(nil)

type h2MuxClientSession struct {
	transport  *http2.Transport
	clientConn *http2.ClientConn
	access     sync.RWMutex
	closed     bool
}

func newH2MuxClient(conn net.Conn) (*h2MuxClientSession, error) {
	session := &h2MuxClientSession{
		transport: &http2.Transport{
			DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
				return conn, nil
			},
			ReadIdleTimeout:  idleTimeout,
			MaxReadFrameSize: buf.BufferSize,
		},
	}
	session.transport.ConnPool = session
	clientConn, err := session.transport.NewClientConn(conn)
	if err != nil {
		return nil, err
	}
	session.clientConn = clientConn
	return session, nil
}

func (s *h2MuxClientSession) GetClientConn(req *http.Request, addr string) (*http2.ClientConn, error) {
	return s.clientConn, nil
}

func (s *h2MuxClientSession) MarkDead(conn *http2.ClientConn) {
	s.Close()
}

func (s *h2MuxClientSession) Open() (net.Conn, error) {
	if s.IsClosed() {
		return nil, net.ErrClosed
	}
	pipeInReader, pipeInWriter := io.Pipe()
	connCtx, cancel := context.WithCancel(context.Background())
	streamCtx, onClose := context.WithCancel(connCtx)
	request := &http.Request{
		Method: http.MethodConnect,
		Body:   &httpRequestBody{PipeReader: pipeInReader, onClose: onClose},
		Header: make(http.Header),
		URL:    &url.URL{Scheme: "https", Host: "localhost"},
	}
	request = request.WithContext(connCtx)
	conn := &httpClientConn{
		httpConn: httpConn{writer: pipeInWriter},
		create:   make(chan struct{}),
		ctx:      streamCtx,
		cancel:   cancel,
	}
	timer := time.AfterFunc(TCPTimeout, cancel)
	go func() {
		response, err := s.transport.RoundTrip(request)
		timer.Stop()
		if err != nil {
			conn.setup(nil, err)
		} else if response.StatusCode != 200 {
			response.Body.Close()
			conn.setup(nil, E.New("unexpected status: ", response.StatusCode, " ", response.Status))
		} else {
			conn.setup(response.Body, nil)
		}
	}()
	return conn, nil
}

func (s *h2MuxClientSession) Accept() (net.Conn, error) {
	return nil, os.ErrInvalid
}

func (s *h2MuxClientSession) NumStreams() int {
	return s.clientConn.State().StreamsActive
}

func (s *h2MuxClientSession) Close() error {
	s.access.Lock()
	defer s.access.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	s.closed = true
	return s.clientConn.Close()
}

func (s *h2MuxClientSession) IsClosed() bool {
	s.access.RLock()
	defer s.access.RUnlock()
	state := s.clientConn.State()
	return s.closed || state.Closed || state.Closing
}

func (s *h2MuxClientSession) CanTakeNewRequest() bool {
	return s.clientConn.CanTakeNewRequest()
}
