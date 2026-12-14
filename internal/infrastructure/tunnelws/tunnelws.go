// Package tunnelws implements the multiplexed WebSocket+yamux data plane for DB tunnels.
package tunnelws

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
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
	BytesTX           *atomic.Int64
	BytesRX           *atomic.Int64
	OnClose           func(reason string)
}

// ListenerOptions configures the local TCP listener run by Client.ServeListenerWithOptions.
type ListenerOptions struct {
	// PostgresTLS intercepts PostgreSQL SSLRequest frames on 127.0.0.1 and
	// terminates TLS locally with an ephemeral self-signed certificate.
	PostgresTLS bool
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

	var idleTriggered atomic.Bool
	stopIdle := startIdleMonitor(sessCtx, opts.IdleTimeout, &lastActivity, func() {
		idleTriggered.Store(true)
		cancel()
		_ = mux.Close()
	})
	defer stopIdle()

	go func() {
		<-sessCtx.Done()
		_ = mux.Close()
	}()

	err = acceptMuxStreams(sessCtx, cancel, mux, opts, dialFn, touch)
	if opts.OnClose != nil {
		opts.OnClose(determineCloseReason(ctx, &idleTriggered))
	}
	return err
}

func determineCloseReason(parent context.Context, idleTriggered *atomic.Bool) string {
	if idleTriggered.Load() {
		return "idle_timeout"
	}
	if errors.Is(parent.Err(), context.DeadlineExceeded) {
		return "max_ttl"
	}
	if parent.Err() != nil {
		return "revoked"
	}
	return "client_close"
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

func acceptMuxStreams(ctx context.Context, cancel context.CancelFunc, mux *yamux.Session, opts ServerOptions, dialFn func(context.Context, string) (net.Conn, error), touch func()) error {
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
		if int(active.Add(1)) > opts.MaxStreams && opts.MaxStreams > 0 {
			active.Add(-1)
			_ = stream.Close()
			continue
		}
		wg.Add(1)
		go func(st net.Conn) {
			defer wg.Done()
			defer active.Add(-1)
			relayToTarget(ctx, st, opts, dialFn, touch)
		}(stream)
	}
}

func relayToTarget(ctx context.Context, stream net.Conn, opts ServerOptions, dialFn func(context.Context, string) (net.Conn, error), touch func()) {
	defer stream.Close()
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	target, err := dialFn(dialCtx, opts.TargetAddr)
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
	relayBidirectional(stream, target, touch, opts.BytesTX, opts.BytesRX)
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
	return c.ServeListenerWithOptions(ctx, ln, ListenerOptions{})
}

// ServeListenerWithOptions accepts local TCP connections on ln with optional protocol handling
// (such as local PostgreSQL SSLRequest TLS termination) and forwards streams over yamux.
func (c *Client) ServeListenerWithOptions(ctx context.Context, ln net.Listener, opts ListenerOptions) error {
	var localTLS *tls.Config
	if opts.PostgresTLS {
		var err error
		if localTLS, err = ephemeralLocalTLSConfig(); err != nil {
			return err
		}
	}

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
		wg.Add(1)
		go func(raw net.Conn) {
			defer wg.Done()
			c.handleLocalConn(serveCtx, raw, localTLS)
		}(conn)
	}
}

func (c *Client) handleLocalConn(ctx context.Context, raw net.Conn, localTLS *tls.Config) {
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = raw.Close()
	})
	defer stop()
	local := raw
	if localTLS != nil {
		prepared, err := preparePostgresConn(ctx, raw, localTLS)
		if err != nil {
			return
		}
		local = prepared
		if prepared != raw {
			defer prepared.Close()
		}
	}
	remote, err := c.mux.OpenStream()
	if err != nil {
		return
	}
	defer remote.Close()
	stopRemote := context.AfterFunc(ctx, func() {
		_ = remote.Close()
	})
	defer stopRemote()
	relayBidirectional(local, remote, nil, nil, nil)
}

var pgSSLRequest = []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}

func preparePostgresConn(ctx context.Context, conn net.Conn, localTLS *tls.Config) (net.Conn, error) {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hdr [8]byte
	n, err := io.ReadFull(conn, hdr[:])
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, err
	}
	if bytes.Equal(hdr[:n], pgSSLRequest) {
		if _, err := conn.Write([]byte{'S'}); err != nil {
			return nil, err
		}
		tlsConn := tls.Server(conn, localTLS)
		_ = tlsConn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		_ = tlsConn.SetDeadline(time.Time{})
		return tlsConn, nil
	}
	return &prefixConn{Conn: conn, prefix: hdr[:n]}, nil
}

type prefixConn struct {
	net.Conn
	prefix []byte
}

func (p *prefixConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func ephemeralLocalTLSConfig() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

type activityReader struct {
	r     io.Reader
	touch func()
	bytes *atomic.Int64
}

func (a activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		if a.bytes != nil {
			a.bytes.Add(int64(n))
		}
		if a.touch != nil {
			a.touch()
		}
	}
	return n, err
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func relayBidirectional(a, b net.Conn, touch func(), aToBBytes, bToABytes *atomic.Int64) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src net.Conn, counter *atomic.Int64) {
		defer wg.Done()
		var r io.Reader = src
		if touch != nil || counter != nil {
			r = activityReader{r: src, touch: touch, bytes: counter}
		}
		_, _ = io.Copy(dst, r)
		closeWrite(dst)
	}
	go copySide(b, a, aToBBytes)
	go copySide(a, b, bToABytes)
	wg.Wait()
}
