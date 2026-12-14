package tunnelws_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/infrastructure/tunnelws"
)

func startEchoTCP(t *testing.T) (addr string, holdCh chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
		_ = ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String(), hold
}

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tunnel-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	parsed, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	srvTLS := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	cliTLS := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	return srvTLS, cliTLS
}

func TestTunnelWS_WebSocketとyamuxで複数ストリームを多重転送できアイドルと最大ストリーム制限が働く(t *testing.T) {
	echoAddr, _ := startEchoTCP(t)
	srvTLS, cliTLS := selfSignedTLS(t)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Db-Branch-Tunnel-Ticket") != "tik-ok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		err := tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
			TargetAddr:        echoAddr,
			IdleTimeout:       5 * time.Second,
			KeepAliveInterval: 2 * time.Second,
			MaxStreams:        12,
		})
		if err != nil && r.Context().Err() == nil {
			t.Logf("ServeHTTP ended: %v", err)
		}
	}))
	srv.TLS = srvTLS
	srv.StartTLS()
	defer srv.Close()

	wsURL := "wss://" + strings.TrimPrefix(srv.URL, "https://") + "/v1/branches/main/tunnels/tun_1/connect"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client, err := tunnelws.Dial(ctx, tunnelws.DialOptions{
		EndpointURL: wsURL,
		BearerToken: "dbb_tok",
		Ticket:      "tik-ok",
		TLSConfig:   cliTLS,
	})
	if err != nil {
		t.Fatalf("Dial = %v", err)
	}
	defer client.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- client.ServeListener(ctx, ln)
	}()

	// 10 concurrent multiplexed streams.
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Errorf("stream %d dial: %v", idx, err)
				return
			}
			defer c.Close()
			payload := fmt.Appendf(nil, "hello-stream-%02d-%s", idx, strings.Repeat("X", 4096))
			if _, err := c.Write(payload); err != nil {
				t.Errorf("stream %d write: %v", idx, err)
				return
			}
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			got, err := io.ReadAll(c)
			if err != nil {
				t.Errorf("stream %d read: %v", idx, err)
				return
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("stream %d mismatch: got %d bytes, want %d bytes", idx, len(got), len(payload))
			}
		}(i)
	}
	wg.Wait()
	cancel()
	<-serveDone
}

func TestTunnelWS_アイドルタイムアウトと最大ストリーム数制限が効く(t *testing.T) {
	echoAddr, _ := startEchoTCP(t)
	srvTLS, cliTLS := selfSignedTLS(t)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idle := 150 * time.Millisecond
		if r.URL.Query().Get("mode") == "maxstreams" {
			idle = 5 * time.Second
		}
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
			TargetAddr:        echoAddr,
			IdleTimeout:       idle,
			KeepAliveInterval: time.Second,
			MaxStreams:        2,
		})
	}))
	srv.TLS = srvTLS
	srv.StartTLS()
	defer srv.Close()

	// 1. Idle timeout closes session quickly when no data flows.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsURL := "wss://" + strings.TrimPrefix(srv.URL, "https://") + "/idle"
	c1, err := tunnelws.Dial(ctx, tunnelws.DialOptions{EndpointURL: wsURL, TLSConfig: cliTLS})
	if err != nil {
		t.Fatalf("Dial idle = %v", err)
	}
	defer c1.Close()
	select {
	case <-c1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle tunnel did not close within timeout")
	}

	// 2. MaxStreams=2 rejects 3rd simultaneous stream while holding 2 open.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	wsURL2 := "wss://" + strings.TrimPrefix(srv.URL, "https://") + "/max?mode=maxstreams"
	c2, err := tunnelws.Dial(ctx2, tunnelws.DialOptions{EndpointURL: wsURL2, TLSConfig: cliTLS})
	if err != nil {
		t.Fatalf("Dial maxstreams = %v", err)
	}
	defer c2.Close()
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	go func() { _ = c2.ServeListener(ctx2, ln2) }()

	openEchoConn := func() net.Conn {
		conn, err := net.DialTimeout("tcp", ln2.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	h1 := openEchoConn()
	defer h1.Close()
	h2 := openEchoConn()
	defer h2.Close()

	// 3rd stream should be closed promptly by server due to MaxStreams=2.
	h3, err := net.DialTimeout("tcp", ln2.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	_ = h3.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = h3.Write([]byte("excess"))
	buf := make([]byte, 16)
	if n, err := h3.Read(buf); err == nil && n > 0 {
		t.Errorf("3rd stream echoed %d bytes despite MaxStreams=2", n)
	}
}

func TestTunnelWS_URL変換と認証失敗とターゲット切断を処理できる(t *testing.T) {
	if got, err := tunnelws.WebSocketURLFromHTTP("https://db.example:7080/sub/", "/v1/branches/b/tunnels/t/connect"); err != nil || got != "wss://db.example:7080/sub/v1/branches/b/tunnels/t/connect" {
		t.Errorf("WebSocketURLFromHTTP https = (%q, %v)", got, err)
	}
	if got, err := tunnelws.WebSocketURLFromHTTP("http://127.0.0.1:7080", "/connect"); err != nil || got != "ws://127.0.0.1:7080/connect" {
		t.Errorf("WebSocketURLFromHTTP http = (%q, %v)", got, err)
	}
	if _, err := tunnelws.WebSocketURLFromHTTP("ftp://bad", "/x"); err == nil {
		t.Error("ftp scheme should fail")
	}
	if _, err := tunnelws.WebSocketURLFromHTTP("://bad", "/x"); err == nil {
		t.Error("malformed URL should fail")
	}

	srvTLS, cliTLS := selfSignedTLS(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing-target":
			if err := tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{}); err == nil {
				t.Error("empty TargetAddr should fail")
			}
		case "/bad-dial":
			_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
				TargetAddr:        "127.0.0.1:1",
				IdleTimeout:       20 * time.Second,
				KeepAliveInterval: time.Second,
				DialTarget: func(context.Context, string) (net.Conn, error) {
					return nil, net.ErrClosed
				},
			})
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	srv.TLS = srvTLS
	srv.StartTLS()
	defer srv.Close()

	// HTTP 401 on upgrade surfaces clear status error.
	badURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, "/deny")
	if _, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: badURL, TLSConfig: cliTLS}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("401 dial = %v", err)
	}
	// Missing target closes cleanly.
	missURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, "/missing-target")
	if c, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: missURL, TLSConfig: cliTLS}); err == nil {
		<-c.Done()
		_ = c.Close()
	}
	// Target dial failure closes the stream without crashing tunnel.
	badDialURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, "/bad-dial")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := tunnelws.Dial(ctx, tunnelws.DialOptions{EndpointURL: badDialURL, TLSConfig: cliTLS})
	if err != nil {
		t.Fatalf("Dial bad-dial = %v", err)
	}
	defer c.Close()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() { _ = c.ServeListener(ctx, ln) }()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("hi"))
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 8)
	_, _ = conn.Read(buf)
	_ = conn.Close()
	cancel()

	// Non-WebSocket GET returns error from ServeHTTP, and dialing closed port errors cleanly.
	reqPlain, _ := http.NewRequest("GET", srv.URL+"/missing-target", nil)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: cliTLS}}
	if resp, err := hc.Do(reqPlain); err == nil {
		_ = resp.Body.Close()
	}
	if _, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: "wss://127.0.0.1:1/x", TLSConfig: cliTLS}); err == nil {
		t.Error("dialing unreachable port should fail")
	}
	// ServeListener exits cleanly when server closes tunnel unexpectedly.
	ctxSrvClose, cancelSrvClose := context.WithCancel(context.Background())
	cIdle, err := tunnelws.Dial(ctxSrvClose, tunnelws.DialOptions{
		EndpointURL:       missURL,
		TLSConfig:         cliTLS,
		KeepAliveInterval: 500 * time.Millisecond,
	})
	if err == nil {
		lnIdle, _ := net.Listen("tcp", "127.0.0.1:0")
		doneIdle := make(chan error, 1)
		go func() { doneIdle <- cIdle.ServeListener(context.Background(), lnIdle) }()
		<-doneIdle
		_ = cIdle.Close()
	}
	cancelSrvClose()

	// Closing listener externally causes ServeListener to return accept error.
	cExt, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: badDialURL, TLSConfig: cliTLS})
	if err != nil {
		t.Fatal(err)
	}
	lnExt, _ := net.Listen("tcp", "127.0.0.1:0")
	doneExt := make(chan error, 1)
	go func() { doneExt <- cExt.ServeListener(context.Background(), lnExt) }()
	_ = lnExt.Close()
	if err := <-doneExt; err == nil {
		t.Error("expected ServeListener error when external listener closed")
	}
	_ = cExt.Close()

	// Plain HTTP ws:// without TLSConfig and default KeepAlive/MaxStreams works.
	echoPlain, _ := startEchoTCP(t)
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{TargetAddr: echoPlain})
	}))
	defer plainSrv.Close()
	wsPlainURL, _ := tunnelws.WebSocketURLFromHTTP(plainSrv.URL, "/")
	cPlain, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: wsPlainURL})
	if err != nil {
		t.Fatalf("plain ws dial = %v", err)
	}
	_ = cPlain.Close()

	// Regression test: cancelling ctx tears down an active relay even when target holds connection open without EOF.
	holdLn, _ := net.Listen("tcp", "127.0.0.1:0")
	defer holdLn.Close()
	heldClosed := make(chan struct{})
	go func() {
		conn, err := holdLn.Accept()
		if err != nil {
			return
		}
		defer close(heldClosed)
		defer conn.Close()
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()
	srvCancelCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	holdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvDone <- tunnelws.ServeHTTP(srvCancelCtx, w, r, tunnelws.ServerOptions{
			TargetAddr:  holdLn.Addr().String(),
			IdleTimeout: 5 * time.Second,
		})
	}))
	defer holdSrv.Close()

	holdWSURL, _ := tunnelws.WebSocketURLFromHTTP(holdSrv.URL, "/")
	cliCtx, cliCancel := context.WithCancel(context.Background())
	defer cliCancel()
	cHold, err := tunnelws.Dial(cliCtx, tunnelws.DialOptions{EndpointURL: holdWSURL})
	if err != nil {
		t.Fatalf("hold dial = %v", err)
	}
	defer cHold.Close()
	cLn, _ := net.Listen("tcp", "127.0.0.1:0")
	defer cLn.Close()
	cliDone := make(chan error, 1)
	go func() { cliDone <- cHold.ServeListener(cliCtx, cLn) }()
	tc, _ := net.DialTimeout("tcp", cLn.Addr().String(), time.Second)
	_, _ = tc.Write([]byte("hold-open"))
	time.Sleep(50 * time.Millisecond)

	// Cancel server session context without closing DB or client socket: both sides must unblock immediately!
	srvCancel()
	cliCancel()
	_ = tc.Close()
	select {
	case <-srvDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP leaked goroutine on ctx cancel with open target conn")
	}
	select {
	case <-heldClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("target DB socket was not closed on ctx cancel")
	}
	<-cliDone
}

func TestTunnelWS_送受信バイト数と終了理由を通知する(t *testing.T) {
	echoAddr, _ := startEchoTCP(t)
	var closeReasonMu sync.Mutex
	var closeReasons []string

	recordClose := func(reason string) {
		closeReasonMu.Lock()
		closeReasons = append(closeReasons, reason)
		closeReasonMu.Unlock()
	}

	// Case 1: idle timeout + BytesTX/BytesRX counters
	var tx, rx atomic.Int64
	doneIdle := make(chan struct{})
	srvIdle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(doneIdle)
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
			TargetAddr:  echoAddr,
			IdleTimeout: 60 * time.Millisecond,
			BytesTX:     &tx,
			BytesRX:     &rx,
			OnClose:     recordClose,
		})
	}))
	defer srvIdle.Close()
	wsIdleURL, _ := tunnelws.WebSocketURLFromHTTP(srvIdle.URL, "/")
	cIdle, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: wsIdleURL})
	if err != nil {
		t.Fatal(err)
	}
	lnIdle, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = cIdle.ServeListener(context.Background(), lnIdle) }()
	conn, _ := net.Dial("tcp", lnIdle.Addr().String())
	_, _ = conn.Write([]byte("hello-bytes"))
	buf := make([]byte, 11)
	_, _ = io.ReadFull(conn, buf)
	_ = conn.Close()
	<-doneIdle
	_ = cIdle.Close()
	_ = lnIdle.Close()
	if tx.Load() != 11 || rx.Load() != 11 {
		t.Fatalf("bytes = (tx:%d, rx:%d), want (11, 11)", tx.Load(), rx.Load())
	}

	// Case 2: client_close when client closes normally
	doneCli := make(chan struct{})
	srvCli := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(doneCli)
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
			TargetAddr:  echoAddr,
			IdleTimeout: 5 * time.Second,
			OnClose:     recordClose,
		})
	}))
	defer srvCli.Close()
	wsCliURL, _ := tunnelws.WebSocketURLFromHTTP(srvCli.URL, "/")
	cCli, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: wsCliURL})
	if err != nil {
		t.Fatal(err)
	}
	_ = cCli.Close()
	<-doneCli

	// Case 3: max_ttl when deadline exceeded, revoked when manually canceled
	for _, tc := range []struct {
		cancelNow bool
	}{{false}, {true}} {
		doneCtx := make(chan struct{})
		var baseCtx context.Context
		var cancel context.CancelFunc
		if tc.cancelNow {
			baseCtx, cancel = context.WithCancel(context.Background())
		} else {
			baseCtx, cancel = context.WithTimeout(context.Background(), 40*time.Millisecond)
		}
		srvCtx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(doneCtx)
			_ = tunnelws.ServeHTTP(baseCtx, w, r, tunnelws.ServerOptions{
				TargetAddr:  echoAddr,
				IdleTimeout: 5 * time.Second,
				OnClose:     recordClose,
			})
		}))
		wsCtxURL, _ := tunnelws.WebSocketURLFromHTTP(srvCtx.URL, "/")
		cCtx, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: wsCtxURL})
		if err != nil {
			t.Fatal(err)
		}
		if tc.cancelNow {
			cancel()
		}
		<-doneCtx
		cancel()
		_ = cCtx.Close()
		srvCtx.Close()
	}

	closeReasonMu.Lock()
	got := append([]string(nil), closeReasons...)
	closeReasonMu.Unlock()
	want := []string{"idle_timeout", "client_close", "max_ttl", "revoked"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("close reasons = %v, want %v", got, want)
	}
}

func TestTunnelWS_PostgresSSLRequestをローカルTLS終端し平文接続も通す(t *testing.T) {
	echoAddr, _ := startEchoTCP(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{TargetAddr: echoAddr})
	}))
	defer srv.Close()

	wsURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, "/")
	c, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{EndpointURL: wsURL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		_ = c.ServeListenerWithOptions(context.Background(), ln, tunnelws.ListenerOptions{PostgresTLS: true})
	}()

	// 1. sslmode=disable (non-SSLRequest startup packet >= 8 bytes) passes through intact.
	plainConn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = plainConn.Write([]byte("PG_START_PACKET"))
	gotPlain := make([]byte, 15)
	if _, err := io.ReadFull(plainConn, gotPlain); err != nil {
		t.Fatalf("plain read = %v", err)
	}
	if string(gotPlain) != "PG_START_PACKET" {
		t.Fatalf("plain echoed %q", gotPlain)
	}
	_ = plainConn.Close()

	// 2. sslmode=require sends PG SSLRequest -> receives 'S' -> TLS handshake -> echoed plaintext.
	tlsTCP, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer tlsTCP.Close()
	sslReq := []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}
	if _, err := tlsTCP.Write(sslReq); err != nil {
		t.Fatal(err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(tlsTCP, ack[:]); err != nil {
		t.Fatalf("read SSL ack = %v", err)
	}
	if ack[0] != 'S' {
		t.Fatalf("SSL ack = %q, want 'S'", ack[0])
	}
	tlsConn := tls.Client(tlsTCP, &tls.Config{InsecureSkipVerify: true})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake = %v", err)
	}
	_, _ = tlsConn.Write([]byte("SELECT 1"))
	gotTLS := make([]byte, 8)
	if _, err := io.ReadFull(tlsConn, gotTLS); err != nil {
		t.Fatalf("TLS read = %v", err)
	}
	if string(gotTLS) != "SELECT 1" {
		t.Fatalf("TLS echoed %q, want SELECT 1", gotTLS)
	}

	// 3. EOF during SSLRequest peek & failed TLS handshake return cleanly without crashing.
	eofConn, _ := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	_, _ = eofConn.Write([]byte{0, 0})
	_ = eofConn.Close()
	badTLS, _ := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	_, _ = badTLS.Write(sslReq)
	var ack2 [1]byte
	_, _ = io.ReadFull(badTLS, ack2[:])
	_, _ = badTLS.Write([]byte("NOT_A_TLS_CLIENT_HELLO"))
	_ = badTLS.Close()
}

func TestTunnelWS_DialHeadersAndIdleTimeout(t *testing.T) {
	echoAddr, _ := startEchoTCP(t)
	var gotAuth string
	reasons := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = tunnelws.ServeHTTP(r.Context(), w, r, tunnelws.ServerOptions{
			TargetAddr:        echoAddr,
			IdleTimeout:       40 * time.Millisecond,
			KeepAliveInterval: 20 * time.Millisecond,
			OnClose: func(reason string) {
				select {
				case reasons <- reason:
				default:
				}
			},
		})
	}))
	defer srv.Close()

	wsURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, "/")
	c, err := tunnelws.Dial(context.Background(), tunnelws.DialOptions{
		EndpointURL: wsURL,
		BearerToken: "tok-secret",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	if gotAuth != "Bearer tok-secret" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	select {
	case reason := <-reasons:
		if reason != "idle_timeout" {
			t.Fatalf("OnClose reason = %q, want idle_timeout", reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for idle_timeout OnClose")
	}
}
