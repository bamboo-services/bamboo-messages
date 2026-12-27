package ws

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type dynamicRoundTripperStub struct {
	base *http.Transport
}

func (d *dynamicRoundTripperStub) RoundTrip(req *http.Request) (*http.Response, error) {
	return d.base.RoundTrip(req)
}

func (d *dynamicRoundTripperStub) BaseTransport() *http.Transport {
	return d.base
}

type wrappingRoundTripperStub struct {
	inner http.RoundTripper
}

func (w *wrappingRoundTripperStub) RoundTrip(req *http.Request) (*http.Response, error) {
	return w.inner.RoundTrip(req)
}

func (w *wrappingRoundTripperStub) Unwrap() http.RoundTripper {
	return w.inner
}

func startEchoWSServer(t *testing.T, useTLS bool) *httptest.Server {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteText([]byte("echo:" + string(data))); err != nil {
				return
			}
		}
	})
	if useTLS {
		return httptest.NewTLSServer(handler)
	}
	return httptest.NewServer(handler)
}

func startConnectProxyServer(t *testing.T, redirectAddr string, wantAuth string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect required", http.StatusMethodNotAllowed)
			return
		}
		if wantAuth != "" && r.Header.Get("Proxy-Authorization") != wantAuth {
			w.Header().Set("Proxy-Authenticate", `Basic realm="proxy"`)
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}
		hits.Add(1)
		upConn, err := net.DialTimeout("tcp", redirectAddr, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = upConn.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		clientConn, bufRW, err := hj.Hijack()
		if err != nil {
			_ = upConn.Close()
			return
		}
		_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		var reader io.Reader = clientConn
		if bufRW != nil && bufRW.Reader.Buffered() > 0 {
			reader = io.MultiReader(bufRW.Reader, clientConn)
		}
		go func() {
			_, _ = io.Copy(upConn, reader)
			_ = upConn.Close()
		}()
		go func() {
			_, _ = io.Copy(clientConn, upConn)
			_ = clientConn.Close()
		}()
	}))
}

func TestDialWithHTTPClient_HTTPConnectProxyAndDynamicTransport(t *testing.T) {
	wsSrv := startEchoWSServer(t, true)
	defer wsSrv.Close()

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret@pwd"))
	var proxyHits atomic.Int32
	proxySrv := startConnectProxyServer(t, wsSrv.Listener.Addr().String(), wantAuth, &proxyHits)
	defer proxySrv.Close()

	pURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	pURL.User = url.UserPassword("alice", "secret@pwd")

	wsTr, ok := wsSrv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected test server transport type: %T", wsSrv.Client().Transport)
	}
	tlsCfg := wsTr.TLSClientConfig.Clone()
	tlsCfg.InsecureSkipVerify = true
	baseTr := &http.Transport{
		Proxy:           http.ProxyURL(pURL),
		TLSClientConfig: tlsCfg,
	}
	// 模拟 interceptorTransport -> netproxy.DynamicTransport 两层包装。
	wrappedClient := &http.Client{
		Transport: &wrappingRoundTripperStub{
			inner: &dynamicRoundTripperStub{base: baseTr},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 使用不可达保留域名证明流量必须经过 HTTP CONNECT 代理而非直连。
	conn, err := DialWithHTTPClient(ctx, "wss://unreachable.invalid:443/v1/responses", map[string]string{
		"Authorization": "Bearer test-key",
	}, wrappedClient)
	if err != nil {
		t.Fatalf("DialWithHTTPClient via HTTP CONNECT failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.WriteText([]byte("ping-proxy")); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if string(payload) != "echo:ping-proxy" {
		t.Fatalf("got payload %q, want %q", string(payload), "echo:ping-proxy")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP CONNECT proxy hit, got %d", proxyHits.Load())
	}
}

func TestDialWithHTTPClient_SOCKS5WithAuth(t *testing.T) {
	wsSrv := startEchoWSServer(t, false)
	defer wsSrv.Close()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var socksHits atomic.Int32
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go serveAuthSOCKS5(c, wsSrv.Listener.Addr().String(), "bob", "s5pass", &socksHits)
		}
	}()

	proxyURL, _ := url.Parse("socks5://bob:s5pass@" + ln.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialWithHTTPClient(ctx, "ws://unreachable.invalid/ws", nil, client)
	if err != nil {
		t.Fatalf("DialWithHTTPClient via SOCKS5 failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.WriteText([]byte("via-socks5")); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if string(payload) != "echo:via-socks5" || socksHits.Load() != 1 {
		t.Fatalf("unexpected socks5 ws result: payload=%q hits=%d", string(payload), socksHits.Load())
	}
}

func serveAuthSOCKS5(conn net.Conn, redirectAddr, wantUser, wantPass string, hits *atomic.Int32) {
	defer func() { _ = conn.Close() }()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	_, _ = conn.Write([]byte{5, 2}) // 要求用户名密码认证

	authHdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, authHdr); err != nil || authHdr[0] != 1 {
		return
	}
	uBuf := make([]byte, int(authHdr[1]))
	if _, err := io.ReadFull(conn, uBuf); err != nil {
		return
	}
	pLen := make([]byte, 1)
	if _, err := io.ReadFull(conn, pLen); err != nil {
		return
	}
	pBuf := make([]byte, int(pLen[0]))
	if _, err := io.ReadFull(conn, pBuf); err != nil {
		return
	}
	if string(uBuf) != wantUser || string(pBuf) != wantPass {
		_, _ = conn.Write([]byte{1, 1})
		return
	}
	_, _ = conn.Write([]byte{1, 0})

	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, reqHdr); err != nil || reqHdr[1] != 1 {
		return
	}
	switch reqHdr[3] {
	case 1:
		_, _ = io.CopyN(io.Discard, conn, 4+2)
	case 3:
		lb := make([]byte, 1)
		_, _ = io.ReadFull(conn, lb)
		_, _ = io.CopyN(io.Discard, conn, int64(lb[0])+2)
	case 4:
		_, _ = io.CopyN(io.Discard, conn, 16+2)
	}
	hits.Add(1)
	up, err := net.DialTimeout("tcp", redirectAddr, 2*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = up.Close() }()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	go func() {
		_, _ = io.Copy(up, conn)
		_ = up.Close()
	}()
	_, _ = io.Copy(conn, up)
}

func TestDialWithHTTPClient_ProxyRejectReturnsHandshakeErrorWithoutLeakingAuth(t *testing.T) {
	var hits atomic.Int32
	proxySrv := startConnectProxyServer(t, "127.0.0.1:1", "Basic expected", &hits)
	defer proxySrv.Close()

	pURL, _ := url.Parse(proxySrv.URL)
	pURL.User = url.UserPassword("alice", "super-secret")
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(pURL)},
	}
	_, err := DialWithHTTPClient(context.Background(), "wss://example.com/v1/responses", nil, client)
	if err == nil {
		t.Fatal("expected 407 error from proxy")
	}
	if strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("error leaked proxy password: %v", err)
	}
}
