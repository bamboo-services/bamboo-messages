package responses

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bamboo-services/bamboo-messages/pkg/ws"
	"github.com/bamboo-services/bamboo-messages/provider"
)

func TestResponsesWebSocket_UsesWithHTTPClientProxyConnect(t *testing.T) {
	// 1. 启动本地 mock OpenAI Responses WebSocket 服务端。
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		conn, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// 读取客户端 response.create 帧。
		_, rawReq, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var reqObj map[string]any
		if err := json.Unmarshal(rawReq, &reqObj); err != nil || reqObj["type"] != "response.create" {
			return
		}

		frames := []string{
			`{"type":"response.created","response":{"id":"resp_ws_proxy_1"}}`,
			`{"type":"response.output_text.delta","delta":"hello via proxy"}`,
			`{"type":"response.completed","response":{"id":"resp_ws_proxy_1","status":"completed"}}`,
		}
		for _, f := range frames {
			if err := conn.WriteText([]byte(f)); err != nil {
				return
			}
		}
	}))
	defer wsSrv.Close()

	// 2. 启动 HTTP CONNECT 代理，将不可达目标域名隧道转发至 mock WS 服务端。
	var proxyConnects atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect required", http.StatusMethodNotAllowed)
			return
		}
		proxyConnects.Add(1)
		up, err := net.DialTimeout("tcp", wsSrv.Listener.Addr().String(), 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = up.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		cli, bufRW, err := hj.Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = cli.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		var reader io.Reader = cli
		if bufRW != nil && bufRW.Reader.Buffered() > 0 {
			reader = io.MultiReader(bufRW.Reader, cli)
		}
		go func() {
			_, _ = io.Copy(up, reader)
			_ = up.Close()
		}()
		go func() {
			_, _ = io.Copy(cli, up)
			_ = cli.Close()
		}()
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}

	// 3. 同时启用 WithHTTPClient 与 WithInterceptor，验证拦截器包装后依然通过代理建连。
	var interceptorCalled atomic.Int32
	prov := NewResponsesProviderWithOptions(
		WithAPIKey("test-api-key"),
		WithBaseURL("ws://unreachable-openai.invalid:80/v1"),
		WithWebSocketMode(true),
		WithHTTPClient(httpClient),
		WithInterceptor(func(_ context.Context, body []byte) ([]byte, error) {
			interceptorCalled.Add(1)
			return body, nil
		}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := prov.Complete(ctx, []provider.Message{
		{Role: provider.RoleUser, Content: "hi"},
	}, &provider.ChatConfig{Model: "gpt-5"})
	if err != nil {
		t.Fatalf("Complete via proxied WebSocket failed: %v", err)
	}
	if res.Content != "hello via proxy" {
		t.Fatalf("unexpected content %q, want %q", res.Content, "hello via proxy")
	}
	if proxyConnects.Load() != 1 {
		t.Fatalf("expected exactly 1 CONNECT tunnel via proxy, got %d", proxyConnects.Load())
	}
	if interceptorCalled.Load() != 1 {
		t.Fatalf("expected interceptor called once, got %d", interceptorCalled.Load())
	}
}
