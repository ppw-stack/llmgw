package workbuddy

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// parseClientHelloJA3 parses a raw TLS ClientHello record (after the 5-byte
// TLS record header) and computes its standard JA3 string and MD5 digest.
func parseClientHelloJA3(record []byte) (ja3String, ja3MD5 string, hasALPN bool, err error) {
	if len(record) < 5 || record[0] != 0x16 {
		return "", "", false, fmt.Errorf("not a TLS handshake record (type=0x%02x len=%d)", record[0], len(record))
	}
	recLen := int(binary.BigEndian.Uint16(record[3:5]))
	body := record[5:]
	if len(body) < recLen || recLen < 42 {
		return "", "", false, fmt.Errorf("truncated TLS handshake record: have %d want %d", len(body), recLen)
	}
	body = body[:recLen]
	if body[0] != 0x01 {
		return "", "", false, fmt.Errorf("not a ClientHello (handshake type=0x%02x)", body[0])
	}
	hsLen := int(body[1])<<16 | int(body[2])<<8 | int(body[3])
	if len(body) < 4+hsLen {
		return "", "", false, fmt.Errorf("truncated ClientHello body")
	}
	p := body[4 : 4+hsLen]
	if len(p) < 34 {
		return "", "", false, fmt.Errorf("short ClientHello header")
	}
	clientVersion := binary.BigEndian.Uint16(p[0:2])
	p = p[34:] // version (2) + random (32)

	if len(p) < 1 {
		return "", "", false, fmt.Errorf("missing session id length")
	}
	sidLen := int(p[0])
	p = p[1:]
	if len(p) < sidLen+2 {
		return "", "", false, fmt.Errorf("truncated session id")
	}
	p = p[sidLen:]

	csLen := int(binary.BigEndian.Uint16(p[0:2]))
	p = p[2:]
	if len(p) < csLen+1 || csLen%2 != 0 {
		return "", "", false, fmt.Errorf("truncated cipher suites")
	}
	ciphers := make([]string, 0, csLen/2)
	for i := 0; i < csLen; i += 2 {
		cs := binary.BigEndian.Uint16(p[i : i+2])
		if isGREASE(cs) {
			continue
		}
		ciphers = append(ciphers, strconv.Itoa(int(cs)))
	}
	p = p[csLen:]

	compLen := int(p[0])
	p = p[1:]
	if len(p) < compLen+2 {
		return "", "", false, fmt.Errorf("truncated compression methods")
	}
	p = p[compLen:]

	extTotalLen := int(binary.BigEndian.Uint16(p[0:2]))
	p = p[2:]
	if len(p) < extTotalLen {
		return "", "", false, fmt.Errorf("truncated extensions")
	}
	p = p[:extTotalLen]

	var (
		exts   []string
		curves []string
		points []string
	)
	for len(p) >= 4 {
		extType := binary.BigEndian.Uint16(p[0:2])
		extLen := int(binary.BigEndian.Uint16(p[2:4]))
		p = p[4:]
		if len(p) < extLen {
			return "", "", false, fmt.Errorf("truncated extension %d", extType)
		}
		extData := p[:extLen]
		p = p[extLen:]
		if isGREASE(extType) {
			continue
		}
		exts = append(exts, strconv.Itoa(int(extType)))
		switch extType {
		case 16: // ALPN
			hasALPN = true
		case 10: // supported_groups
			if len(extData) >= 2 {
				listLen := int(binary.BigEndian.Uint16(extData[0:2]))
				for i := 2; i+1 < len(extData) && i < 2+listLen; i += 2 {
					g := binary.BigEndian.Uint16(extData[i : i+2])
					if !isGREASE(g) {
						curves = append(curves, strconv.Itoa(int(g)))
					}
				}
			}
		case 11: // ec_point_formats
			if len(extData) >= 1 {
				listLen := int(extData[0])
				for i := 1; i < len(extData) && i < 1+listLen; i++ {
					points = append(points, strconv.Itoa(int(extData[i])))
				}
			}
		}
	}

	ja3String = strings.Join([]string{
		strconv.Itoa(int(clientVersion)),
		strings.Join(ciphers, "-"),
		strings.Join(exts, "-"),
		strings.Join(curves, "-"),
		strings.Join(points, "-"),
	}, ",")
	sum := md5.Sum([]byte(ja3String))
	return ja3String, hex.EncodeToString(sum[:]), hasALPN, nil
}

func isGREASE(v uint16) bool {
	return (v&0x0f0f) == 0x0a0a && (v>>8) == (v&0xff)
}

func TestOfficialNodeHelloSpecJA3(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	helloCh := make(chan []byte, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		hdr := make([]byte, 5)
		if _, rerr := io.ReadFull(conn, hdr); rerr != nil {
			return
		}
		recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		rec := make([]byte, 5+recLen)
		copy(rec, hdr)
		if _, rerr := io.ReadFull(conn, rec[5:]); rerr != nil {
			return
		}
		helloCh <- rec
	}()

	tr := NewNodeTLSTransport(NodeTLSTransportOptions{
		BaseTLSConfig: &tls.Config{ServerName: "www.workbuddy.cn"},
	})
	defer tr.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Handshake is expected to fail after the server closes without ServerHello.
	_, _ = tr.DialTLSContext(ctx, "tcp", ln.Addr().String())

	select {
	case raw := <-helloCh:
		ja3Str, ja3Hash, hasALPN, parseErr := parseClientHelloJA3(raw)
		if parseErr != nil {
			t.Fatalf("parse ClientHello: %v", parseErr)
		}
		if hasALPN {
			t.Fatalf("ClientHello unexpectedly sent ALPN extension (ja3=%s)", ja3Str)
		}
		if ja3Hash != OfficialNodeJA3 {
			t.Fatalf("JA3 MD5 = %s (raw=%s), want %s", ja3Hash, ja3Str, OfficialNodeJA3)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ClientHello")
	}
}

func TestNodeTLSTransportDirectHTTPSAndHTTP11(t *testing.T) {
	t.Parallel()
	var gotProto string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Proto
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	baseTr, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("httptest TLS server transport is not *http.Transport")
	}
	tr := NewNodeTLSTransport(NodeTLSTransportOptions{
		BaseTLSConfig: baseTr.TLSClientConfig,
	})
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Get(srv.URL + "/v2/test")
	if err != nil {
		t.Fatalf("HTTPS GET failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("response = %d %q", resp.StatusCode, body)
	}
	if gotProto != "HTTP/1.1" {
		t.Fatalf("proto = %q, want HTTP/1.1", gotProto)
	}
}

func TestNodeTLSTransportHTTPConnectProxy(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proxied-ok")
	}))
	defer upstream.Close()

	var (
		connectHits atomic.Int32
		gotAuth     atomic.Value
	)
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() {
		for {
			clientConn, aerr := proxyLn.Accept()
			if aerr != nil {
				return
			}
			go func(cc net.Conn) {
				defer cc.Close()
				br := bufio.NewReader(cc)
				req, rerr := http.ReadRequest(br)
				if rerr != nil || req.Method != http.MethodConnect {
					return
				}
				connectHits.Add(1)
				gotAuth.Store(req.Header.Get("Proxy-Authorization"))
				targetConn, derr := net.DialTimeout("tcp", req.Host, 3*time.Second)
				if derr != nil {
					_, _ = io.WriteString(cc, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer targetConn.Close()
				_, _ = io.WriteString(cc, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(targetConn, br)
					close(done)
				}()
				_, _ = io.Copy(cc, targetConn)
				<-done
			}(clientConn)
		}
	}()

	proxyURL, err := url.Parse("http://alice:secret@" + proxyLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	baseTr, ok := upstream.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("upstream TLS server transport is not *http.Transport")
	}
	tr := NewNodeTLSTransport(NodeTLSTransportOptions{
		ProxyURL:      proxyURL,
		BaseTLSConfig: baseTr.TLSClientConfig,
	})
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Get(upstream.URL + "/ping")
	if err != nil {
		t.Fatalf("proxied HTTPS GET failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "proxied-ok" {
		t.Fatalf("body = %q, want proxied-ok", body)
	}
	if connectHits.Load() != 1 {
		t.Fatalf("proxy CONNECT hits = %d, want 1", connectHits.Load())
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	if got, _ := gotAuth.Load().(string); got != wantAuth {
		t.Fatalf("Proxy-Authorization = %q, want %q", got, wantAuth)
	}
}

func TestNodeTLSTransportSOCKS5Proxy(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "socks5-ok")
	}))
	defer upstream.Close()

	var socksHits atomic.Int32
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socksLn.Close()
	go func() {
		for {
			cc, aerr := socksLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var hdr [2]byte
				if _, rerr := io.ReadFull(c, hdr[:]); rerr != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, hdr[1])
				if _, rerr := io.ReadFull(c, methods); rerr != nil {
					return
				}
				// Select username/password auth (0x02).
				_, _ = c.Write([]byte{0x05, 0x02})
				var authHdr [2]byte
				if _, rerr := io.ReadFull(c, authHdr[:]); rerr != nil || authHdr[0] != 0x01 {
					return
				}
				user := make([]byte, authHdr[1])
				if _, rerr := io.ReadFull(c, user); rerr != nil {
					return
				}
				var passLen [1]byte
				if _, rerr := io.ReadFull(c, passLen[:]); rerr != nil {
					return
				}
				pass := make([]byte, passLen[0])
				if _, rerr := io.ReadFull(c, pass); rerr != nil {
					return
				}
				if string(user) != "bob" || string(pass) != "pw123" {
					_, _ = c.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = c.Write([]byte{0x01, 0x00})

				var reqHdr [4]byte
				if _, rerr := io.ReadFull(c, reqHdr[:]); rerr != nil || reqHdr[1] != 0x01 {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ip [4]byte
					if _, rerr := io.ReadFull(c, ip[:]); rerr != nil {
						return
					}
					host = net.IP(ip[:]).String()
				case 0x03:
					var n [1]byte
					if _, rerr := io.ReadFull(c, n[:]); rerr != nil {
						return
					}
					name := make([]byte, n[0])
					if _, rerr := io.ReadFull(c, name); rerr != nil {
						return
					}
					host = string(name)
				default:
					return
				}
				var portBuf [2]byte
				if _, rerr := io.ReadFull(c, portBuf[:]); rerr != nil {
					return
				}
				port := binary.BigEndian.Uint16(portBuf[:])
				targetConn, derr := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))), 3*time.Second)
				if derr != nil {
					return
				}
				defer targetConn.Close()
				socksHits.Add(1)
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(targetConn, c)
					close(done)
				}()
				_, _ = io.Copy(c, targetConn)
				<-done
			}(cc)
		}
	}()

	proxyURL, err := url.Parse("socks5h://bob:pw123@" + socksLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	baseTr, ok := upstream.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("upstream TLS server transport is not *http.Transport")
	}
	tr := NewNodeTLSTransport(NodeTLSTransportOptions{
		ProxyURL:      proxyURL,
		BaseTLSConfig: baseTr.TLSClientConfig,
	})
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Get(upstream.URL + "/ping")
	if err != nil {
		t.Fatalf("SOCKS5 proxied HTTPS GET failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "socks5-ok" {
		t.Fatalf("body = %q, want socks5-ok", body)
	}
	if socksHits.Load() != 1 {
		t.Fatalf("SOCKS5 hits = %d, want 1", socksHits.Load())
	}
}
