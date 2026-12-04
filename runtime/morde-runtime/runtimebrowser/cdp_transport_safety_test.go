package runtimebrowser

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCDPConnectorRejectsUnsafeEndpoints(t *testing.T) {
	for _, endpoint := range []string{
		"https://localhost:9222", "http://example.com:9222", "http://127.0.0.1:9222/path",
		"http://127.0.0.1:9222/?token=secret", "http://user@localhost:9222", "http://localhost:9222/#fragment",
	} {
		t.Run(endpoint, func(t *testing.T) {
			if _, err := newCDPConnector(endpoint); err == nil {
				t.Fatal("unsafe CDP endpoint was accepted")
			}
		})
	}
	for _, endpoint := range []string{"", "http://localhost:9222/", "http://127.0.0.1", "http://[::1]:9222"} {
		if _, err := newCDPConnector(endpoint); err != nil {
			t.Errorf("loopback endpoint %q rejected: %v", endpoint, err)
		}
	}
}

func TestCDPVersionResponseCannotRedirectBrowserControl(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"server rejected request", http.StatusForbidden, "denied"},
		{"empty body", http.StatusOK, ""},
		{"malformed json", http.StatusOK, "{"},
		{"oversized body", http.StatusOK, strings.Repeat("x", maxCDPHandshakeBody+1)},
		{"missing browser", http.StatusOK, `{"webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools"}`},
		{"missing websocket", http.StatusOK, `{"Browser":"Chromium"}`},
		{"external websocket", http.StatusOK, `{"Browser":"Chromium","webSocketDebuggerUrl":"ws://192.0.2.1:9222/devtools"}`},
		{"wrong loopback service", http.StatusOK, `{"Browser":"Chromium","webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/json/version" {
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			connector, err := newCDPConnector(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			if conn, err := connector.Connect(context.Background()); err == nil {
				_ = conn.Close()
				t.Fatal("invalid or untrusted CDP response was accepted")
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	connector, err := newCDPConnector(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Connect(nil); err == nil {
		t.Fatal("nil context accepted")
	}
	if _, err := connector.Connect(context.Background()); err == nil {
		t.Fatal("redirect was followed")
	}
}

func TestCDPTransportUsesScopedSessionsAndSanitizesErrors(t *testing.T) {
	// A local fake CDP service handles only synthetic requests; no browser is opened.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Browser": "Chromium/test", "webSocketDebuggerUrl": "ws://" + r.Host + "/devtools/browser/test",
			})
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		digest := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(digest[:]))
		reader := &webSocket{conn: conn, reader: rw.Reader}
		for {
			payload, opcode, err := reader.readMessage()
			if err != nil || opcode != 1 {
				return
			}
			var request struct {
				ID        uint64 `json:"id"`
				Method    string `json:"method"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(payload, &request) != nil {
				return
			}
			result := any(map[string]any{})
			switch request.Method {
			case "Target.getBrowserContexts":
				result = map[string]any{"browserContextIds": []string{"context1"}}
			case "Target.createBrowserContext":
				result = map[string]any{"browserContextId": "context2"}
			case "Target.getTargets":
				result = map[string]any{"targetInfos": []map[string]string{{"targetId": "target1", "type": "page"}}}
			case "Target.createTarget":
				result = map[string]any{"targetId": "target2"}
			case "Target.attachToTarget":
				result = map[string]any{"sessionId": "session1"}
			case "Runtime.evaluate":
				result = map[string]any{"observedSession": request.SessionID}
			}
			response := map[string]any{"id": request.ID, "sessionId": request.SessionID, "result": result}
			if request.Method == "Target.activateTarget" {
				response = map[string]any{"id": request.ID, "error": map[string]any{"code": -32000, "message": "sensitive-token"}}
			}
			encoded, _ := json.Marshal(response)
			// An asynchronous event must not be mistaken for the response.
			if err := writeServerFrame(rw.Writer, []byte(`{"method":"Target.changed"}`)); err != nil {
				return
			}
			if err := writeServerFrame(rw.Writer, encoded); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	connector, err := newCDPConnector(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	browser, err := connector.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	if version, err := browser.Version(ctx); err != nil || version != "Chromium/test" {
		t.Fatalf("version = %q, %v", version, err)
	}
	if contexts, err := browser.BrowserContexts(ctx); err != nil || len(contexts) != 1 || contexts[0] != "context1" {
		t.Fatalf("contexts = %v, %v", contexts, err)
	}
	if id, err := browser.CreateBrowserContext(ctx, true); err != nil || id != "context2" {
		t.Fatalf("created context = %q, %v", id, err)
	}
	if err := browser.DisposeBrowserContext(ctx, "context2"); err != nil {
		t.Fatal(err)
	}
	if targets, err := browser.Targets(ctx); err != nil || len(targets) != 1 || targets[0].TargetID != "target1" {
		t.Fatalf("targets = %v, %v", targets, err)
	}
	if id, err := browser.CreateTarget(ctx, "context2", "about:blank", true); err != nil || id != "target2" {
		t.Fatalf("created target = %q, %v", id, err)
	}
	if err := browser.ActivateTarget(ctx, "target2"); err == nil || !strings.Contains(err.Error(), "-32000") || strings.Contains(err.Error(), "sensitive-token") {
		t.Fatalf("CDP error was not sanitized: %v", err)
	}
	target, err := browser.AttachTarget(ctx, "target2")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	var result struct {
		ObservedSession string `json:"observedSession"`
	}
	if err := target.Call(ctx, "Runtime.evaluate", map[string]any{}, &result); err != nil || result.ObservedSession != "session1" {
		t.Fatalf("target session = %q, %v", result.ObservedSession, err)
	}
	if _, err := browser.CreateTarget(ctx, "invalid context!", "about:blank", false); err == nil {
		t.Fatal("invalid browser context accepted")
	}
	if _, err := browser.AttachTarget(ctx, "invalid target!"); err == nil {
		t.Fatal("invalid target accepted")
	}
}

func writeServerFrame(writer *bufio.Writer, payload []byte) error {
	if len(payload) < 126 {
		if _, err := writer.Write([]byte{0x81, byte(len(payload))}); err != nil {
			return err
		}
	} else {
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(payload)))
		if _, err := writer.Write(append([]byte{0x81, 126}, length[:]...)); err != nil {
			return err
		}
	}
	if _, err := writer.Write(payload); err != nil {
		return err
	}
	return writer.Flush()
}
