package workbuddy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestNormalizeWireHeaderCaseOnWire(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	rawHeadersCh := make(chan string, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		br := bufio.NewReader(conn)
		var sb strings.Builder
		for {
			line, rerr := br.ReadString('\n')
			if rerr != nil {
				break
			}
			sb.WriteString(line)
			if line == "\r\n" {
				break
			}
		}
		rawHeadersCh <- sb.String()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}()

	req, err := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/v2/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0")
	req.Header.Set("X-Stainless-OS", "Windows")
	req.Header.Set("X-Stainless-Arch", "x64")
	req.Header.Set("X-Stainless-Lang", "js")
	req.Header.Set("X-Stainless-Package-Version", "7.39.0")
	req.Header.Set("X-Stainless-Runtime", "node")
	req.Header.Set("X-Stainless-Runtime-Version", "v22.21.1")
	req.Header.Set("X-Stainless-Retry-Count", "0")
	req.Header.Set("X-Conversation-ID", "019b1234-5678-7abc-8def-0123456789ab")
	req.Header.Set("X-Conversation-Request-ID", "0123456789abcdef0123456789abcdef")
	req.Header.Set("X-Conversation-Message-ID", "fedcba9876543210fedcba9876543210")
	req.Header.Set("X-Request-ID", "fedcba9876543210fedcba9876543210")
	req.Header.Set("X-Root-Request-ID", "0123456789abcdef0123456789abcdef")
	req.Header.Set("X-Trace-ID", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	req.Header.Set("X-IDE-Type", "WorkBuddy")
	req.Header.Set("X-IDE-Name", "WorkBuddy")
	req.Header.Set("X-IDE-Version", "5.13.2")
	req.Header.Set("X-B3-TraceId", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	req.Header.Set("X-B3-ParentSpanId", "bbbbbbbbbbbbbbbb")
	req.Header.Set("X-B3-SpanId", "cccccccccccccccc")
	req.Header.Set("X-B3-Sampled", "1")
	req.Header.Set("b3", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-cccccccccccccccc-1-bbbbbbbbbbbbbbbb")
	req.Header.Set("traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-cccccccccccccccc-01")
	req.Header.Set("baggage", "buddyId=,buddyName=")

	NormalizeWireHeaderCase(req.Header)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	var raw string
	select {
	case raw = <-rawHeadersCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for raw wire headers")
	}

	for _, want := range []string{
		"\r\nUser-Agent: WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0\r\n",
		"\r\nx-stainless-os: Windows\r\n",
		"\r\nx-stainless-arch: x64\r\n",
		"\r\nx-stainless-lang: js\r\n",
		"\r\nx-stainless-package-version: 7.39.0\r\n",
		"\r\nx-stainless-runtime: node\r\n",
		"\r\nx-stainless-runtime-version: v22.21.1\r\n",
		"\r\nx-stainless-retry-count: 0\r\n",
		"\r\nX-Conversation-ID: ",
		"\r\nX-Conversation-Request-ID: ",
		"\r\nX-Conversation-Message-ID: ",
		"\r\nX-Request-ID: ",
		"\r\nX-Root-Request-ID: ",
		"\r\nX-Trace-ID: ",
		"\r\nX-IDE-Type: WorkBuddy\r\n",
		"\r\nX-IDE-Name: WorkBuddy\r\n",
		"\r\nX-IDE-Version: 5.13.2\r\n",
		"\r\nX-B3-TraceId: ",
		"\r\nX-B3-ParentSpanId: ",
		"\r\nX-B3-SpanId: ",
		"\r\nb3: ",
		"\r\ntraceparent: ",
		"\r\nbaggage: ",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("wire headers missing exact %q\nfull wire headers:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "Go-http-client") {
		t.Errorf("unexpected Go-http-client UA leaked:\n%s", raw)
	}
}
