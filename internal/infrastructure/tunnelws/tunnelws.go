// Package tunnelws implements the multiplexed WebSocket+yamux data plane for DB tunnels.
package tunnelws

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// TicketHeader is the single-use tunnel authentication header for /connect.
const TicketHeader = "X-Db-Branch-Tunnel-Ticket"

// maxWSMessageBytes bounds incoming WebSocket messages while accommodating MaxStreamWindowSize (1 MiB).
const maxWSMessageBytes = 4 * 1024 * 1024

// ServerOptions configures one server-side WebSocket tunnel session.
type ServerOptions struct {
	TargetAddr        string
	IdleTimeout       time.Duration
	KeepAliveInterval time.Duration
	MaxStreams        int
	DialTarget        func(ctx context.Context, addr string) (net.Conn, error)
}

// ServeHTTP upgrades the HTTP/1.1 connection to WebSocket and multiplexes yamux streams to opts.TargetAddr.
func ServeHTTP(ctx context.Context, w http.ResponseWriter, r *http.Request, opts ServerOptions) error {
	// Origin is already verified by httpapi handler, so skip coder/websocket's browser-oriented Origin check.
	wsConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return err
	}
	return ServeWebSocketConn(ctx, wsConn, opts)
}

// ServeWebSocketConn runs the yamux server over an accepted WebSocket connection until closed or timed out.
func ServeWebSocketConn(ctx context.Context, wsConn *websocket.Conn, opts ServerOptions) error {
	if opts.TargetAddr == "" {
		_ = wsConn.Close(websocket.StatusInternalError, "missing target")
		return errors.New("missing target address")
	}
	dialFn := opts.DialTarget
	if dialFn == nil {
		dialFn = defaultDialTarget
	}
	keepAlive := opts.KeepAliveInterval
	if keepAlive <= 0 {
		keepAlive = 15 * time.Second
	}
	maxStreams := opts.MaxStreams
	if maxStreams <= 0 {
		maxStreams = 64
	}

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Bound WebSocket frame/message size to prevent memory exhaustion DoS.
	wsConn.SetReadLimit(maxWSMessageBytes)
	netConn := websocket.NetConn(sessCtx, wsConn, websocket.MessageBinary)
	defer netConn.Close()

	ycfg := yamuxConfig(keepAlive)
	mux, err := yamux.Server(netConn, ycfg)
	if err != nil {
		return err
	}
	defer mux.Close()

	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	touch := func() { lastActivity.Store(time.Now().UnixNano()) }

	stopIdle := startIdleMonitor(sessCtx, opts.IdleTimeout, &lastActivity, func() {
		cancel()
		_ = mux.Close()
	})
	defer stopIdle()

	go func() {
		<-sessCtx.Done()
		_ = mux.Close()
	}()

	return acceptMuxStreams(sessCtx, cancel, mux, opts.TargetAddr, maxStreams, dialFn, touch)
}

func defaultDialTarget(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	d.Timeout = 10 * time.Second
	return d.DialContext(ctx, "tcp", addr)
}

func yamuxConfig(keepAlive time.Duration) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.AcceptBacklog = 256
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = keepAlive
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.MaxStreamWindowSize = 1024 * 1024
	cfg.LogOutput = io.Discard
	return cfg
}

func startIdleMonitor(ctx context.Context, idleTimeout time.Duration, lastActivity *atomic.Int64, onIdle func()) func() {
	if idleTimeout <= 0 {
		return func() {}
	}
	interval := max(idleTimeout/3, 20*time.Millisecond)
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-tick.C:
				if time.Since(time.Unix(0, lastActivity.Load())) >= idleTimeout {
					onIdle()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

func acceptMuxStreams(ctx context.Context, cancel context.CancelFunc, mux *yamux.Session, targetAddr string, maxStreams int, dialFn func(context.Context, string) (net.Conn, error), touch func()) error {
	var active atomic.Int32
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	for {
		stream, err := mux.AcceptStream()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		touch()
		if int(active.Add(1)) > maxStreams {
			active.Add(-1)
			_ = stream.Close()
			continue
		}
		wg.Add(1)
		go func(st net.Conn) {
			defer wg.Done()
			defer active.Add(-1)
			relayToTarget(ctx, st, targetAddr, dialFn, touch)
		}(stream)
	}
}

func relayToTarget(ctx context.Context, stream net.Conn, targetAddr string, dialFn func(context.Context, string) (net.Conn, error), touch func()) {
	defer stream.Close()
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	target, err := dialFn(dialCtx, targetAddr)
	cancel()
	if err != nil {
		return
	}
	defer target.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = target.Close()
		_ = stream.Close()
	})
	defer stop()
	relayBidirectional(stream, target, touch)
}

// DialOptions configures a client-side WebSocket+yamux tunnel connection.
type DialOptions struct {
	EndpointURL       string
	BearerToken       string
	Ticket            string
	TLSConfig         *tls.Config
	KeepAliveInterval time.Duration
}

// Client manages one client-side yamux-over-WebSocket tunnel session.
type Client struct {
	wsConn  *websocket.Conn
	netConn net.Conn
	mux     *yamux.Session
}

// WebSocketURLFromHTTP converts an https:// (or http:// in tests) base URL + path into wss:// (or ws://).
func WebSocketURLFromHTTP(baseURL, path string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", baseURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	basePath := strings.TrimRight(u.Path, "/")
	u.Path = basePath + path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// Dial establishes an HTTP/1.1 WebSocket connection and starts a yamux client session.
func Dial(ctx context.Context, opts DialOptions) (*Client, error) {
	var tlsCfg *tls.Config
	if opts.TLSConfig != nil {
		tlsCfg = opts.TLSConfig.Clone()
		tlsCfg.NextProtos = []string{"http/1.1"}
	}
	hc := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     tlsCfg,
			Proxy:               http.ProxyFromEnvironment,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
	hdr := http.Header{}
	if opts.BearerToken != "" {
		hdr.Set("Authorization", "Bearer "+opts.BearerToken)
	}
	if opts.Ticket != "" {
		hdr.Set(TicketHeader, opts.Ticket)
	}
	wsConn, resp, err := websocket.Dial(ctx, opts.EndpointURL, &websocket.DialOptions{
		HTTPClient: hc,
		HTTPHeader: hdr,
	})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("websocket upgrade failed (status %d): %w", resp.StatusCode, err)
		}
		return nil, err
	}
	wsConn.SetReadLimit(maxWSMessageBytes)
	netConn := websocket.NetConn(context.Background(), wsConn, websocket.MessageBinary)
	keepAlive := opts.KeepAliveInterval
	if keepAlive <= 0 {
		keepAlive = 15 * time.Second
	}
	mux, err := yamux.Client(netConn, yamuxConfig(keepAlive))
	if err != nil {
		_ = netConn.Close()
		return nil, err
	}
	return &Client{wsConn: wsConn, netConn: netConn, mux: mux}, nil
}

// Done is closed when the underlying yamux/WebSocket session closes.
func (c *Client) Done() <-chan struct{} {
	return c.mux.CloseChan()
}

// Close closes the yamux session and underlying WebSocket connection.
func (c *Client) Close() error {
	_ = c.mux.Close()
	return c.netConn.Close()
}

// ServeListener accepts local TCP connections on ln and forwards each over a multiplexed yamux stream.
func (c *Client) ServeListener(ctx context.Context, ln net.Listener) error {
	serveCtx, cancel := context.WithCancel(ctx)

	go func() {
		select {
		case <-serveCtx.Done():
		case <-c.Done():
			cancel()
		}
		_ = ln.Close()
	}()

	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if serveCtx.Err() != nil {
				return nil
			}
			return err
		}
		stream, err := c.mux.OpenStream()
		if err != nil {
			_ = conn.Close()
			if serveCtx.Err() != nil || c.mux.IsClosed() {
				return nil
			}
			return err
		}
		wg.Add(1)
		go func(local net.Conn, remote net.Conn) {
			defer wg.Done()
			defer local.Close()
			defer remote.Close()
			stop := context.AfterFunc(serveCtx, func() {
				_ = local.Close()
				_ = remote.Close()
			})
			defer stop()
			relayBidirectional(local, remote, nil)
		}(conn, stream)
	}
}

type activityReader struct {
	r     io.Reader
	touch func()
}

func (a activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 && a.touch != nil {
		a.touch()
	}
	return n, err
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func relayBidirectional(a, b net.Conn, touch func()) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src net.Conn) {
		defer wg.Done()
		var r io.Reader = src
		if touch != nil {
			r = activityReader{r: src, touch: touch}
		}
		_, _ = io.Copy(dst, r)
		closeWrite(dst)
	}
	go copySide(a, b)
	go copySide(b, a)
	wg.Wait()
}
