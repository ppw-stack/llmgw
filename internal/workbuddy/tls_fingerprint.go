package workbuddy

import (
	"bufio"
	"context"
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
	"time"

	utls "github.com/refraction-networking/utls"
)

// OfficialNodeJA3 is the JA3 MD5 fingerprint of WorkBuddy desktop 5.13.2's
// Electron/Node.js 22 (OpenSSL 3.x) HTTPS client without ALPN.
const OfficialNodeJA3 = "71dc8c533dd919ae9f4963224a4ba8fd"

const (
	nodeTLSHandshakeTimeout = 15 * time.Second
	proxyHandshakeTimeout   = 15 * time.Second
)

// OfficialNodeHelloSpec returns a fresh uTLS ClientHelloSpec that matches the
// official WorkBuddy desktop 5.13.2 Node.js 22 / OpenSSL 3.x TLS ClientHello
// (JA3 71dc8c533dd919ae9f4963224a4ba8fd, JA4 t13d0a1200_5d04281c6031_b76c5ee2507d,
// HTTP/1.1 without ALPN). A fresh spec is allocated per handshake because uTLS
// mutates extension state during ApplyPreset.
func OfficialNodeHelloSpec() *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		TLSVersMin: utls.VersionTLS12,
		TLSVersMax: utls.VersionTLS13,
		CipherSuites: []uint16{
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
			utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
			utls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			utls.TLS_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
		CompressionMethods: []uint8{0x00},
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.UtlsExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateOnceAsClient},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
				utls.X25519,
				utls.CurveP256,
				utls.CurveP384,
			}},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{0x00}},
			&utls.SessionTicketExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				utls.ECDSAWithP256AndSHA256,
				utls.PSSWithSHA256,
				utls.PKCS1WithSHA256,
				utls.ECDSAWithP384AndSHA384,
				utls.PSSWithSHA384,
				utls.PKCS1WithSHA384,
				utls.PSSWithSHA512,
				utls.PKCS1WithSHA512,
				utls.PKCS1WithSHA1,
			}},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519}}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
			&utls.SupportedVersionsExtension{Versions: []uint16{
				utls.VersionTLS13,
				utls.VersionTLS12,
			}},
		},
	}
}

// NodeTLSTransportOptions configures an *http.Transport that speaks HTTPS with
// WorkBuddy desktop 5.13.2's Node.js 22 / OpenSSL 3.x TLS ClientHello
// fingerprint over direct connections as well as HTTP/HTTPS CONNECT and SOCKS5
// proxies.
type NodeTLSTransportOptions struct {
	// ProxyURL pins an explicit proxy for this transport. When nil, the
	// process environment (HTTP_PROXY / HTTPS_PROXY / NO_PROXY) applies.
	ProxyURL *url.URL
	// DirectDial dials target addresses directly (without a proxy).
	DirectDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// ProxyDial dials proxy servers. When nil, DirectDial is used.
	ProxyDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// BaseTLSConfig supplies optional RootCAs / InsecureSkipVerify / ServerName
	// overrides (for example from httptest.NewTLSServer).
	BaseTLSConfig         *tls.Config
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	IdleConnTimeout       time.Duration
	ExpectContinueTimeout time.Duration
	ResponseHeaderTimeout time.Duration
}

// NewNodeTLSTransport builds an *http.Transport configured for WorkBuddy's
// Node.js 22 / OpenSSL 3.x TLS ClientHello and HTTP/1.1 semantics.
//
// Go's net/http skips DialTLSContext whenever Transport.Proxy returns a
// non-nil HTTP proxy URL, falling back to standard crypto/tls inside the
// CONNECT tunnel. To ensure uTLS is always used (even via HTTP CONNECT or
// SOCKS5 proxies), Proxy returns nil for https:// URLs and DialTLSContext
// establishes the proxy tunnel itself before running the uTLS handshake.
func NewNodeTLSTransport(opts NodeTLSTransportOptions) *http.Transport {
	var fixedProxy *url.URL
	if opts.ProxyURL != nil {
		cp := *opts.ProxyURL
		fixedProxy = &cp
	}
	directDial := opts.DirectDial
	if directDial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		directDial = d.DialContext
	}
	proxyDial := opts.ProxyDial
	if proxyDial == nil {
		proxyDial = directDial
	}
	var baseTLS *tls.Config
	if opts.BaseTLSConfig != nil {
		baseTLS = opts.BaseTLSConfig.Clone()
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 32
	}
	maxIdlePerHost := opts.MaxIdleConnsPerHost
	if maxIdlePerHost <= 0 {
		maxIdlePerHost = 16
	}
	idleTimeout := opts.IdleConnTimeout
	if idleTimeout <= 0 {
		idleTimeout = 90 * time.Second
	}
	expectContinue := opts.ExpectContinueTimeout
	if expectContinue <= 0 {
		expectContinue = time.Second
	}

	proxyForPlainHTTP := func(req *http.Request) (*url.URL, error) {
		if req.URL != nil && strings.EqualFold(req.URL.Scheme, "https") {
			return nil, nil
		}
		if fixedProxy != nil {
			return fixedProxy, nil
		}
		return http.ProxyFromEnvironment(req)
	}

	dialPlain := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if fixedProxy != nil {
			return proxyDial(ctx, network, addr)
		}
		return directDial(ctx, network, addr)
	}

	dialTLS := func(ctx context.Context, network, addr string) (net.Conn, error) {
		effectiveProxy := fixedProxy
		if effectiveProxy == nil {
			probe := &http.Request{URL: &url.URL{Scheme: "https", Host: addr}}
			u, err := http.ProxyFromEnvironment(probe)
			if err != nil {
				return nil, fmt.Errorf("resolve HTTPS proxy for %s: %w", addr, err)
			}
			effectiveProxy = u
		}

		var (
			rawConn net.Conn
			err     error
		)
		if effectiveProxy != nil {
			rawConn, err = dialViaProxy(ctx, proxyDial, effectiveProxy, addr, baseTLS)
		} else {
			rawConn, err = directDial(ctx, network, addr)
		}
		if err != nil {
			return nil, err
		}

		host, _, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			host = addr
		}
		ucfg := &utls.Config{
			ServerName: host,
			MinVersion: utls.VersionTLS12,
			MaxVersion: utls.VersionTLS13,
		}
		if baseTLS != nil {
			ucfg.RootCAs = baseTLS.RootCAs
			ucfg.InsecureSkipVerify = baseTLS.InsecureSkipVerify
			if baseTLS.ServerName != "" {
				ucfg.ServerName = baseTLS.ServerName
			}
		}

		uconn := utls.UClient(rawConn, ucfg, utls.HelloCustom)
		if err := uconn.ApplyPreset(OfficialNodeHelloSpec()); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("apply WorkBuddy TLS fingerprint: %w", err)
		}

		hsCtx, cancel := withMaxTimeout(ctx, nodeTLSHandshakeTimeout)
		defer cancel()
		if err := uconn.HandshakeContext(hsCtx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("WorkBuddy uTLS handshake with %s: %w", host, err)
		}
		return uconn, nil
	}

	return &http.Transport{
		Proxy:                 proxyForPlainHTTP,
		DialContext:           dialPlain,
		DialTLSContext:        dialTLS,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       idleTimeout,
		ExpectContinueTimeout: expectContinue,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		ForceAttemptHTTP2:     false,
		// An empty non-nil TLSNextProto disables automatic HTTP/2 upgrade so
		// requests stay on HTTP/1.1, matching WorkBuddy's ALPN-less handshake.
		TLSNextProto: make(map[string]func(string, *tls.Conn) http.RoundTripper),
	}
}

func withMaxTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func dialViaProxy(
	ctx context.Context,
	proxyDial func(ctx context.Context, network, addr string) (net.Conn, error),
	proxyURL *url.URL,
	targetAddr string,
	baseTLS *tls.Config,
) (net.Conn, error) {
	scheme := strings.ToLower(strings.TrimSpace(proxyURL.Scheme))
	switch scheme {
	case "http", "https":
		return dialHTTPConnectProxy(ctx, proxyDial, proxyURL, targetAddr, baseTLS)
	case "socks5", "socks5h":
		return dialSOCKS5Proxy(ctx, proxyDial, proxyURL, targetAddr)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func proxyHostPort(proxyURL *url.URL) (string, error) {
	host := proxyURL.Hostname()
	if host == "" {
		return "", errors.New("proxy URL has no host")
	}
	port := proxyURL.Port()
	if port == "" {
		switch strings.ToLower(proxyURL.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(host, port), nil
}

func dialHTTPConnectProxy(
	ctx context.Context,
	proxyDial func(ctx context.Context, network, addr string) (net.Conn, error),
	proxyURL *url.URL,
	targetAddr string,
	baseTLS *tls.Config,
) (net.Conn, error) {
	proxyAddr, err := proxyHostPort(proxyURL)
	if err != nil {
		return nil, err
	}
	conn, err := proxyDial(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("dial proxy %s: %w", proxyAddr, err)
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsCfg := &tls.Config{ServerName: proxyURL.Hostname()}
		if baseTLS != nil {
			tlsCfg.RootCAs = baseTLS.RootCAs
			tlsCfg.InsecureSkipVerify = baseTLS.InsecureSkipVerify
		}
		tconn := tls.Client(conn, tlsCfg)
		hsCtx, cancel := withMaxTimeout(ctx, proxyHandshakeTimeout)
		hsErr := tconn.HandshakeContext(hsCtx)
		cancel()
		if hsErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("TLS handshake with HTTPS proxy %s: %w", proxyAddr, hsErr)
		}
		conn = tconn
	}

	stopWatch := watchConnDeadline(ctx, conn, proxyHandshakeTimeout)
	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if proxyURL.User != nil {
		creds := proxyURL.User.Username()
		if pass, ok := proxyURL.User.Password(); ok {
			creds += ":" + pass
		}
		connectReq.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(creds)))
	}
	if err := connectReq.Write(conn); err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, fmt.Errorf("write proxy CONNECT for %s: %w", targetAddr, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, connectReq)
	stopWatch()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read proxy CONNECT response for %s: %w", targetAddr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT %s rejected: %s", targetAddr, resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func dialSOCKS5Proxy(
	ctx context.Context,
	proxyDial func(ctx context.Context, network, addr string) (net.Conn, error),
	proxyURL *url.URL,
	targetAddr string,
) (net.Conn, error) {
	proxyAddr, err := proxyHostPort(proxyURL)
	if err != nil {
		return nil, err
	}
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("split target address %q: %w", targetAddr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, fmt.Errorf("invalid target port %q", portStr)
	}

	conn, err := proxyDial(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("dial SOCKS5 proxy %s: %w", proxyAddr, err)
	}
	stopWatch := watchConnDeadline(ctx, conn, proxyHandshakeTimeout)
	defer func() {
		if stopWatch != nil {
			stopWatch()
		}
	}()

	var greeting []byte
	if proxyURL.User != nil {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greeting = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greeting); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 greeting write: %w", err)
	}
	var methodReply [2]byte
	if _, err := io.ReadFull(conn, methodReply[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 greeting read: %w", err)
	}
	if methodReply[0] != 0x05 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 unexpected version 0x%02x", methodReply[0])
	}
	switch methodReply[1] {
	case 0x00:
		// No authentication required.
	case 0x02:
		if proxyURL.User == nil {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 proxy requires username/password authentication")
		}
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 credentials exceed 255 bytes")
		}
		authBuf := make([]byte, 0, 3+len(user)+len(pass))
		authBuf = append(authBuf, 0x01, byte(len(user)))
		authBuf = append(authBuf, user...)
		authBuf = append(authBuf, byte(len(pass)))
		authBuf = append(authBuf, pass...)
		if _, err := conn.Write(authBuf); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 auth write: %w", err)
		}
		var authReply [2]byte
		if _, err := io.ReadFull(conn, authReply[:]); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 auth read: %w", err)
		}
		if authReply[1] != 0x00 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 proxy authentication failed")
		}
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 proxy selected unsupported auth method 0x%02x", methodReply[1])
	}

	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			_ = conn.Close()
			return nil, fmt.Errorf("invalid SOCKS5 target host %q", host)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	req = append(req, portBytes[:]...)
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 connect write: %w", err)
	}

	var replyHdr [4]byte
	if _, err := io.ReadFull(conn, replyHdr[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 connect reply read: %w", err)
	}
	if replyHdr[0] != 0x05 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 connect reply unexpected version 0x%02x", replyHdr[0])
	}
	if replyHdr[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 connect to %s failed with code 0x%02x", targetAddr, replyHdr[1])
	}
	var discardLen int
	switch replyHdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var nameLen [1]byte
		if _, err := io.ReadFull(conn, nameLen[:]); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS5 reply domain length read: %w", err)
		}
		discardLen = int(nameLen[0]) + 2
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 reply unsupported address type 0x%02x", replyHdr[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(discardLen)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 reply bound address read: %w", err)
	}

	stopWatch()
	stopWatch = nil
	return conn, nil
}

// watchConnDeadline applies ctx's deadline (capped by fallback) and aborts
// blocked I/O promptly if ctx is canceled, clearing the deadline when stopped.
func watchConnDeadline(ctx context.Context, conn net.Conn, fallback time.Duration) func() {
	deadline := time.Now().Add(fallback)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()
	return func() {
		close(done)
		<-exited
		_ = conn.SetDeadline(time.Time{})
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}
