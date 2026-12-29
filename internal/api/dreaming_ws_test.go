package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dreamingStatusWSURL(serverURL string) string {
	return "ws" + strings.TrimPrefix(serverURL, "http") + "/api/setup/dreaming/status/ws"
}

func dreamingStatusHeaders() http.Header {
	headers := make(http.Header)
	headers.Set(callerHeader, callerToken)
	headers.Set(contextHead, adminContext)
	return headers
}

func readDreamingStatusChange(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read status change: %v", err)
	}
	if got := string(message); got != dreamingStatusChangedFrame {
		t.Fatalf("frame = %q, want %q", got, dreamingStatusChangedFrame)
	}
}

func TestDreamingStatusWebSocketNotifiesQueueChanges(t *testing.T) {
	e := newDreamEnv(t, true)
	if rec := e.put(t, validOn); rec.Code != http.StatusOK {
		t.Fatalf("enable dreaming: %d: %s", rec.Code, rec.Body)
	}
	e.bind(t, "a-1")
	server := httptest.NewServer(e.h)
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), dreamingStatusHeaders())
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := e.d.RunNowAll(context.Background()); err != nil {
		t.Fatalf("run now: %v", err)
	}
	// The round and enqueue notifications may be coalesced, but the client gets
	// one invalidation and then reads the committed state over HTTP.
	readDreamingStatusChange(t, conn)
}

func TestDreamingStatusWebSocketNotifiesSettingsChanges(t *testing.T) {
	e := newDreamEnv(t, true)
	server := httptest.NewServer(e.h)
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), dreamingStatusHeaders())
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if rec := e.put(t, `{"frequency":"weekly"}`); rec.Code != http.StatusOK {
		t.Fatalf("update settings: %d: %s", rec.Code, rec.Body)
	}
	readDreamingStatusChange(t, conn)
}

func TestDreamingStatusWebSocketUsesTheAdminGate(t *testing.T) {
	e := newDreamEnv(t, true)
	server := httptest.NewServer(e.h)
	defer server.Close()

	for _, test := range []struct {
		name       string
		credential string
		caller     string
		want       int
	}{
		{name: "missing credential", caller: adminContext, want: http.StatusUnauthorized},
		{name: "non admin", credential: callerToken, caller: plainContext, want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := make(http.Header)
			if test.credential != "" {
				headers.Set(callerHeader, test.credential)
			}
			if test.caller != "" {
				headers.Set(contextHead, test.caller)
			}
			conn, response, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), headers)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil {
				t.Fatal("websocket dial succeeded, want an admin-gate refusal")
			}
			if response == nil || response.StatusCode != test.want {
				t.Fatalf("response = %+v, want status %d (error %v)", response, test.want, err)
			}
		})
	}
}

func TestDreamingStatusWebSocketIsUnavailableWithTheOtherRoutes(t *testing.T) {
	h, _ := newSetupAPI(t, setupHub())
	if rec := setupGet(t, h, "/api/setup/dreaming/status/ws", callerToken, adminContext); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable websocket route = %d, want 503", rec.Code)
	}
	if rec := setupGet(t, h, "/api/setup/dreaming/status/ws", "", adminContext); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unavailable websocket route without credential = %d, want 401", rec.Code)
	}
}

func TestDreamingStatusWebSocketOrigin(t *testing.T) {
	e := newDreamEnv(t, true)
	server := httptest.NewServer(e.h)
	defer server.Close()

	t.Run("same origin", func(t *testing.T) {
		headers := dreamingStatusHeaders()
		headers.Set("Origin", server.URL)
		conn, _, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), headers)
		if err != nil {
			t.Fatalf("same-origin dial: %v", err)
		}
		_ = conn.Close()
	})

	t.Run("cross origin direct", func(t *testing.T) {
		headers := dreamingStatusHeaders()
		headers.Set("Origin", "https://console.example")
		conn, response, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), headers)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || response == nil || response.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin dial = %v, response %+v; want forbidden", err, response)
		}
	})

	t.Run("forwarded by the hub", func(t *testing.T) {
		headers := dreamingStatusHeaders()
		headers.Set("Origin", "https://console.example")
		headers.Set("X-Ainsel-Forwarded-Prefix", "/plugins/memory")
		conn, _, err := websocket.DefaultDialer.Dial(dreamingStatusWSURL(server.URL), headers)
		if err != nil {
			t.Fatalf("hub-forwarded dial: %v", err)
		}
		_ = conn.Close()
	})
}
