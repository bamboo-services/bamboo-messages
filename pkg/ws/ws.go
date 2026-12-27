package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RFC 6455 WebSocket 魔数 GUID。
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// WebSocket 帧操作码（Opcode）。
const (
	OpcodeContinuation = 0x0
	OpcodeText         = 0x1
	OpcodeBinary       = 0x2
	OpcodeClose        = 0x8
	OpcodePing         = 0x9
	OpcodePong         = 0xA
)

// 默认最大单条消息大小（32MB），防止恶意超大帧耗尽内存。
const defaultMaxMessageSize = 32 << 20

// HandshakeError 表示 WebSocket 握手阶段的 HTTP 非 101 响应错误。
//
// 当服务端拒绝协议升级（如返回 400 Bad Request、401 Unauthorized、404 Not Found 等）时，
// [Dial] 会返回此错误类型。调用方可通过类型断言或 errors.As 提取服务端返回的 HTTP 状态码与响应体。
type HandshakeError struct {
	// StatusCode 是服务端返回的 HTTP 响应状态码（非 101）。
	StatusCode int

	// Body 是服务端返回的完整原始响应体字节切片。
	Body []byte
}

func (e *HandshakeError) Error() string {
	if len(e.Body) > 0 {
		return fmt.Sprintf("websocket handshake failed with status %d: %s", e.StatusCode, string(e.Body))
	}
	return fmt.Sprintf("websocket handshake failed with status %d", e.StatusCode)
}

// Conn 封装一条符合 RFC 6455 的轻量级 WebSocket 连接（纯标准库实现，零外部依赖）。
//
// 支持客户端模式（isClient=true，发送帧自动加掩码）与服务端模式（isClient=false，发送帧不加掩码）。
// WriteMessage 内部加互斥锁，可安全并发调用；ReadMessage 由单个读取循环调用。
type Conn struct {
	netConn  net.Conn
	br       *bufio.Reader
	writeMu  sync.Mutex
	isClient bool
	closed   bool
}

// Dial 发起客户端 WebSocket 握手并返回已建立双向连接的 [*Conn]。
//
// 参数：
//   - ctx: 上下文，控制 TCP 建连、TLS 握手以及 HTTP 升级请求的整体超时与取消；
//   - rawURL: 目标服务端地址（支持 ws:// 与 wss://；传入 http:// 或 https:// 会被自动纠正为对应 WS 协议）；
//   - headers: 附加 HTTP 请求头（如 Authorization、User-Agent 等；Sec-WebSocket-* 头由内部自动生成）。
//
// 错误处理：
//   - 若目标服务端返回非 101 状态码，返回包含状态码与响应体的 [*HandshakeError]；
//   - 若网络不可达、TLS 证书不合法或握手密钥回执不匹配，返回对应底层的 error。
func Dial(ctx context.Context, rawURL string, headers map[string]string) (*Conn, error) {
	return DialWithHTTPClient(ctx, rawURL, headers, nil)
}

// DialWithHTTPClient 复用指定 [*http.Client] 的传输层配置发起客户端 WebSocket 握手。
//
// 当 client 为 nil 时，等价于 [Dial] 直接建连；当 client 非 nil 时，按如下优先级解析底层传输层：
//  1. 解包标准 [*http.Transport] 或实现 BaseTransport/CurrentTransport/ProxyTransport/Unwrap 的动态代理 RoundTripper；
//  2. 若命中 [http.Transport.Proxy]，自动通过 HTTP/HTTPS CONNECT 隧道（含 Proxy-Authorization 与 ProxyConnectHeader）
//     或纯标准库 RFC 1928/1929 SOCKS5 隧道建立到目标主机的底层连接；
//  3. 若未提取到 [*http.Transport] 但自定义 RoundTripper 实现了 DialProxyContext 或 DialContext，则使用其拨号；
//  4. 若目标为 wss://，复用 [http.Transport.TLSClientConfig]（克隆后补齐 ServerName 与 MinVersion）完成 TLS 握手，
//     再执行 RFC 6455 WebSocket 升级握手。
func DialWithHTTPClient(ctx context.Context, rawURL string, headers map[string]string, client *http.Client) (*Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := normalizeWSURL(rawURL)
	if err != nil {
		return nil, err
	}

	hostPort := u.Host
	if u.Port() == "" {
		if u.Scheme == "wss" {
			hostPort = net.JoinHostPort(u.Hostname(), "443")
		} else {
			hostPort = net.JoinHostPort(u.Hostname(), "80")
		}
	}

	var rt http.RoundTripper
	if client != nil {
		rt = client.Transport
		if rt == nil {
			rt = http.DefaultTransport
		}
	}

	tr, customDial := extractTransportAndDialer(rt)
	netConn, err := dialUnderlyingConn(ctx, u, hostPort, tr, customDial)
	if err != nil {
		return nil, err
	}

	if u.Scheme == "wss" {
		tlsCfg := cloneTLSConfigForHost(tr, u.Hostname())
		tlsConn := tls.Client(netConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = netConn.Close()
			return nil, err
		}
		netConn = tlsConn
	}

	// 构造 Sec-WebSocket-Key
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = netConn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes)

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", secKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, v := range headers {
		if strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, "Upgrade") ||
			strings.EqualFold(k, "Connection") ||
			strings.EqualFold(k, "Sec-WebSocket-Key") ||
			strings.EqualFold(k, "Sec-WebSocket-Version") {
			continue
		}
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
	}
	reqBuf.WriteString("\r\n")

	if deadline, ok := ctx.Deadline(); ok {
		_ = netConn.SetDeadline(deadline)
	}
	if _, err := netConn.Write(reqBuf.Bytes()); err != nil {
		_ = netConn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(netConn, 32*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = netConn.Close()
		return nil, err
	}
	_ = netConn.SetDeadline(time.Time{})

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		_ = netConn.Close()
		return nil, &HandshakeError{
			StatusCode: resp.StatusCode,
			Body:       body,
		}
	}

	wantAccept := computeAcceptKey(secKey)
	if gotAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); gotAccept != wantAccept {
		_ = netConn.Close()
		return nil, fmt.Errorf("websocket invalid Sec-WebSocket-Accept: got %q, want %q", gotAccept, wantAccept)
	}

	return &Conn{
		netConn:  netConn,
		br:       br,
		isClient: true,
	}, nil
}

type wsDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func extractTransportAndDialer(rt http.RoundTripper) (*http.Transport, wsDialFunc) {
	var customDial wsDialFunc
	for depth := 0; rt != nil && depth < 8; depth++ {
		switch t := rt.(type) {
		case *http.Transport:
			return t, customDial
		case interface{ BaseTransport() *http.Transport }:
			if base := t.BaseTransport(); base != nil {
				return base, customDial
			}
			return nil, customDial
		case interface{ CurrentTransport() *http.Transport }:
			if cur := t.CurrentTransport(); cur != nil {
				return cur, customDial
			}
			return nil, customDial
		case interface{ ProxyTransport() *http.Transport }:
			if pt := t.ProxyTransport(); pt != nil {
				return pt, customDial
			}
			return nil, customDial
		}
		if customDial == nil {
			if pd, ok := rt.(interface {
				DialProxyContext(ctx context.Context, network, addr string) (net.Conn, error)
			}); ok {
				customDial = pd.DialProxyContext
			} else if dc, ok := rt.(interface {
				DialContext(ctx context.Context, network, addr string) (net.Conn, error)
			}); ok {
				customDial = dc.DialContext
			}
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			break
		}
		rt = unwrapper.Unwrap()
	}
	return nil, customDial
}

func cloneTLSConfigForHost(tr *http.Transport, serverName string) *tls.Config {
	var cfg *tls.Config
	if tr != nil && tr.TLSClientConfig != nil {
		cfg = tr.TLSClientConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

func dialUnderlyingConn(
	ctx context.Context,
	targetURL *url.URL,
	targetHostPort string,
	tr *http.Transport,
	customDial wsDialFunc,
) (net.Conn, error) {
	var rawDial wsDialFunc
	switch {
	case tr != nil && tr.DialContext != nil:
		rawDial = tr.DialContext
	case customDial != nil:
		rawDial = customDial
	default:
		var d net.Dialer
		rawDial = d.DialContext
	}

	if tr == nil || tr.Proxy == nil {
		return rawDial(ctx, "tcp", targetHostPort)
	}

	// 将 ws/wss 映射为 http/https 后再交给 Transport.Proxy，确保标准 http.ProxyFromEnvironment
	// 正确识别 HTTPS_PROXY（同时兼容自定义动态代理的 scheme 匹配与 Bypass 绕过判定）。
	proxyReqURL := *targetURL
	if proxyReqURL.Scheme == "wss" {
		proxyReqURL.Scheme = "https"
	} else {
		proxyReqURL.Scheme = "http"
	}
	proxyURL, err := tr.Proxy(&http.Request{
		Method: http.MethodGet,
		URL:    &proxyReqURL,
		Host:   proxyReqURL.Host,
	})
	if err != nil {
		return nil, fmt.Errorf("websocket: resolve proxy: %w", err)
	}
	if proxyURL == nil {
		return rawDial(ctx, "tcp", targetHostPort)
	}

	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		return dialViaHTTPConnectProxy(ctx, rawDial, tr, proxyURL, targetHostPort)
	case "socks5", "socks5h":
		return dialViaSOCKS5Proxy(ctx, rawDial, proxyURL, targetHostPort)
	default:
		return nil, fmt.Errorf("websocket: unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func dialViaHTTPConnectProxy(
	ctx context.Context,
	rawDial wsDialFunc,
	tr *http.Transport,
	proxyURL *url.URL,
	targetHostPort string,
) (net.Conn, error) {
	proxyScheme := strings.ToLower(proxyURL.Scheme)
	proxyHostPort := proxyURL.Host
	if proxyURL.Port() == "" {
		defaultPort := "80"
		if proxyScheme == "https" {
			defaultPort = "443"
		}
		proxyHostPort = net.JoinHostPort(proxyURL.Hostname(), defaultPort)
	}

	conn, err := rawDial(ctx, "tcp", proxyHostPort)
	if err != nil {
		return nil, err
	}

	if proxyScheme == "https" {
		tlsConn := tls.Client(conn, cloneTLSConfigForHost(tr, proxyURL.Hostname()))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetHostPort},
		Host:   targetHostPort,
		Header: make(http.Header),
	}
	if tr != nil && tr.ProxyConnectHeader != nil {
		for k, vals := range tr.ProxyConnectHeader {
			for _, v := range vals {
				connectReq.Header.Add(k, v)
			}
		}
	}
	if tr != nil && tr.GetProxyConnectHeader != nil {
		extra, hdrErr := tr.GetProxyConnectHeader(ctx, proxyURL, targetHostPort)
		if hdrErr != nil {
			_ = conn.Close()
			return nil, hdrErr
		}
		for k, vals := range extra {
			for _, v := range vals {
				connectReq.Header.Add(k, v)
			}
		}
	}
	if proxyURL.User != nil && connectReq.Header.Get("Proxy-Authorization") == "" {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		connectReq.Header.Set("Proxy-Authorization", "Basic "+cred)
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := connectReq.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, &HandshakeError{
			StatusCode: resp.StatusCode,
			Body:       body,
		}
	}
	_ = resp.Body.Close()

	if br.Buffered() > 0 {
		return &bufferedWSConn{Conn: conn, reader: br}, nil
	}
	return conn, nil
}

func dialViaSOCKS5Proxy(
	ctx context.Context,
	rawDial wsDialFunc,
	proxyURL *url.URL,
	targetHostPort string,
) (net.Conn, error) {
	proxyHostPort := proxyURL.Host
	if proxyURL.Port() == "" {
		proxyHostPort = net.JoinHostPort(proxyURL.Hostname(), "1080")
	}
	targetHost, portStr, err := net.SplitHostPort(targetHostPort)
	if err != nil {
		return nil, fmt.Errorf("websocket: invalid target address %q: %w", targetHostPort, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("websocket: invalid target port %q", portStr)
	}

	conn, err := rawDial(ctx, "tcp", proxyHostPort)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	hasAuth := proxyURL.User != nil
	var greet []byte
	if hasAuth {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if methodResp[0] != 0x05 {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket: unexpected socks5 version %d", methodResp[0])
	}
	switch methodResp[1] {
	case 0x00:
		// 无需认证
	case 0x02:
		if !hasAuth {
			_ = conn.Close()
			return nil, errors.New("websocket: socks5 proxy requires authentication")
		}
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			_ = conn.Close()
			return nil, errors.New("websocket: socks5 credentials exceed 255 bytes")
		}
		authBuf := make([]byte, 0, 3+len(user)+len(pass))
		authBuf = append(authBuf, 0x01, byte(len(user)))
		authBuf = append(authBuf, user...)
		authBuf = append(authBuf, byte(len(pass)))
		authBuf = append(authBuf, pass...)
		if _, err := conn.Write(authBuf); err != nil {
			_ = conn.Close()
			return nil, err
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if authResp[1] != 0x00 {
			_ = conn.Close()
			return nil, fmt.Errorf("websocket: socks5 username/password authentication failed (status %d)", authResp[1])
		}
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("websocket: socks5 proxy rejected auth methods (0x%02x)", methodResp[1])
	}

	// RFC 1928 CONNECT 请求
	reqBuf := make([]byte, 0, 7+len(targetHost))
	reqBuf = append(reqBuf, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			reqBuf = append(reqBuf, 0x01)
			reqBuf = append(reqBuf, ip4...)
		} else {
			reqBuf = append(reqBuf, 0x04)
			reqBuf = append(reqBuf, ip.To16()...)
		}
	} else {
		if len(targetHost) > 255 {
			_ = conn.Close()
			return nil, errors.New("websocket: socks5 target hostname exceeds 255 bytes")
		}
		reqBuf = append(reqBuf, 0x03, byte(len(targetHost)))
		reqBuf = append(reqBuf, targetHost...)
	}
	reqBuf = append(reqBuf, byte(portNum>>8), byte(portNum&0xff))
	if _, err := conn.Write(reqBuf); err != nil {
		_ = conn.Close()
		return nil, err
	}

	var repHdr [4]byte
	if _, err := io.ReadFull(conn, repHdr[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if repHdr[0] != 0x05 || repHdr[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket: socks5 CONNECT failed with reply code 0x%02x", repHdr[1])
	}
	var discardLen int
	switch repHdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(conn, ln[:]); err != nil {
			_ = conn.Close()
			return nil, err
		}
		discardLen = int(ln[0]) + 2
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("websocket: socks5 unsupported reply address type 0x%02x", repHdr[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(discardLen)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

type bufferedWSConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedWSConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// Upgrade 将服务端收到的标准 HTTP 请求升级为 WebSocket 连接（RFC 6455）。
//
// 内部执行步骤：
//  1. 校验请求头 Connection 是否包含 Upgrade，以及 Upgrade 是否为 websocket；
//  2. 提取并校验客户端 Sec-WebSocket-Key 是否合法存在；
//  3. 通过 [http.Hijacker] 劫持底层 TCP 连接；
//  4. 按照 RFC 6455 规范计算 Sec-WebSocket-Accept 并向客户端写入 HTTP 101 Switching Protocols 响应头。
//
// 参数：
//   - w: 当前 HTTP 请求的 ResponseWriter（必须实现 [http.Hijacker] 接口）；
//   - r: 当前接收到的 HTTP 请求指针。
//
// 成功时返回配置为服务端模式（isClient=false）的 [*Conn]；失败时向客户端写入相应 HTTP 错误并返回 error。
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!headerContainsToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("websocket: missing Upgrade or Connection header")
	}
	secKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if secKey == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("websocket: missing Sec-WebSocket-Key")
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "webserver does not support hijacking", http.StatusInternalServerError)
		return nil, errors.New("websocket: response writer does not implement http.Hijacker")
	}

	netConn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}

	accept := computeAcceptKey(secKey)
	var respBuf bytes.Buffer
	respBuf.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	respBuf.WriteString("Upgrade: websocket\r\n")
	respBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&respBuf, "Sec-WebSocket-Accept: %s\r\n\r\n", accept)

	if _, err := netConn.Write(respBuf.Bytes()); err != nil {
		_ = netConn.Close()
		return nil, err
	}

	return &Conn{
		netConn:  netConn,
		br:       rw.Reader,
		isClient: false,
	}, nil
}

// ReadMessage 读取下一条完整的文本或二进制消息。
//
// 核心行为：
//   - 分片续接：自动组装连续的 Continuation 分片帧，直到 FIN 标志为 true 的完整消息；
//   - 自动保活：收到 OpcodePing 时在内部自动应答 OpcodePong 帧；收到 OpcodePong 时静默丢弃；
//   - 关闭处理：收到 OpcodeClose 时自动回发关闭帧、关闭底层网络连接并返回 [io.EOF]；
//   - 长度保护：单条消息超过默认上限 32MB 时返回错误，防止恶意攻击。
//
// 并发约束：
//
//	ReadMessage 非并发安全，同一时间必须由单个 goroutine 顺序读取。
func (c *Conn) ReadMessage() (opcode byte, payload []byte, err error) {
	var msgBuf bytes.Buffer
	var msgOpcode byte
	inFragment := false

	for {
		fin, op, frameData, frameErr := c.readFrame()
		if frameErr != nil {
			return 0, nil, frameErr
		}

		switch op {
		case OpcodePing:
			_ = c.writeFrame(OpcodePong, frameData)
			continue
		case OpcodePong:
			continue
		case OpcodeClose:
			_ = c.writeFrame(OpcodeClose, nil)
			_ = c.Close()
			return OpcodeClose, nil, io.EOF
		case OpcodeText, OpcodeBinary:
			if inFragment {
				return 0, nil, errors.New("websocket: unexpected data opcode inside fragmented message")
			}
			msgOpcode = op
			msgBuf.Write(frameData)
			if fin {
				return msgOpcode, msgBuf.Bytes(), nil
			}
			inFragment = true
		case OpcodeContinuation:
			if !inFragment {
				return 0, nil, errors.New("websocket: unexpected continuation frame")
			}
			if msgBuf.Len()+len(frameData) > defaultMaxMessageSize {
				return 0, nil, errors.New("websocket: fragmented message exceeds max size")
			}
			msgBuf.Write(frameData)
			if fin {
				return msgOpcode, msgBuf.Bytes(), nil
			}
		default:
			return 0, nil, fmt.Errorf("websocket: unsupported opcode %d", op)
		}
	}
}

// WriteText 发送一条 UTF-8 文本消息（OpcodeText）。
//
// 客户端模式下发送会自动生成随机 4 字节掩码；服务端模式下发送不带掩码。
// 内部使用互斥锁保护，可由多个 goroutine 并发安全调用。
func (c *Conn) WriteText(data []byte) error {
	return c.writeFrame(OpcodeText, data)
}

// Close 优雅关闭 WebSocket 连接。
//
// 首先并发安全地尝试发送一次标准关闭帧（OpcodeClose），随后关闭底层 TCP 网络连接。
// 多次重复调用是安全的且不会发生 panic。
func (c *Conn) Close() error {
	c.writeMu.Lock()
	if !c.closed {
		c.closed = true
		_ = c.writeFrameLocked(OpcodeClose, nil)
	}
	c.writeMu.Unlock()
	return c.netConn.Close()
}

func (c *Conn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > defaultMaxMessageSize {
		return false, 0, nil, fmt.Errorf("websocket: frame payload too large (%d bytes)", length)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload = make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}

	return fin, opcode, payload, nil
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return c.writeFrameLocked(opcode, payload)
}

func (c *Conn) writeFrameLocked(opcode byte, payload []byte) error {
	var buf bytes.Buffer
	b0 := byte(0x80) | (opcode & 0x0F) // FIN = 1
	buf.WriteByte(b0)

	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}

	n := len(payload)
	switch {
	case n <= 125:
		buf.WriteByte(maskBit | byte(n))
	case n <= 65535:
		buf.WriteByte(maskBit | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		buf.Write(ext[:])
	default:
		buf.WriteByte(maskBit | 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		buf.Write(ext[:])
	}

	if c.isClient {
		var maskKey [4]byte
		_, _ = rand.Read(maskKey[:])
		buf.Write(maskKey[:])
		masked := make([]byte, n)
		for i := 0; i < n; i++ {
			masked[i] = payload[i] ^ maskKey[i%4]
		}
		buf.Write(masked)
	} else if n > 0 {
		buf.Write(payload)
	}

	_, err := c.netConn.Write(buf.Bytes())
	return err
}

func computeAcceptKey(secKey string) string {
	h := sha1.New()
	h.Write([]byte(secKey))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func normalizeWSURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return nil, fmt.Errorf("websocket: unsupported URL scheme %q", u.Scheme)
	}
	return u, nil
}

func headerContainsToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
