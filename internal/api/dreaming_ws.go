package api

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/gorilla/websocket"
)

const (
	dreamingStatusWSRoute      = "GET /api/setup/dreaming/status/ws"
	dreamingStatusChangedFrame = `{"type":"dreaming-status-changed"}`
	dreamingStatusWriteTimeout = 5 * time.Second
)

var dreamingStatusUpgrader = websocket.Upgrader{
	CheckOrigin: checkDreamingStatusOrigin,
}

// checkDreamingStatusOrigin keeps browser upgrades same-origin. The hub's
// reverse proxy rewrites Host to the plugin endpoint and adds the credential,
// context and forwarded-prefix headers below; it has already authenticated the
// admin and stripped caller-supplied ainsel headers. Those markers let an
// upgrade forwarded by that proxy retain the console origin. A direct request
// cannot use that exception without the hub's authenticated headers.
func checkDreamingStatusOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Non-browser clients do not send Origin.
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	// The caller is read through hubpkg rather than off the header: on pluginApi 1.2
	// the verifier has replaced X-Ainsel-Context with the signed caller it checked.
	_, hasCaller := hubpkg.CallerFromRequest(r)
	return r.Header.Get("X-Ainsel-Credential") != "" &&
		hasCaller &&
		r.Header.Get("X-Ainsel-Forwarded-Prefix") != ""
}

// serveDreamingStatusWS upgrades only after setupGate has authenticated the
// caller. The read pump owns connection closure; the write side only sends a
// small invalidation frame, never status data or credentials.
func serveDreamingStatusWS(w http.ResponseWriter, r *http.Request, driver *dreamqueue.Driver) {
	conn, err := dreamingStatusUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	// The plugin HTTP server has read/write timeouts for ordinary requests. A
	// hijacked websocket must have those request deadlines cleared.
	if err := conn.UnderlyingConn().SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return
	}

	changes, unsubscribe := driver.StatusChanges()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	defer func() {
		unsubscribe()
		_ = conn.Close()
		<-readDone
	}()

	for {
		select {
		case <-changes:
			// A slow or abandoned client must not hold up the queue driver.
			// Each connection has its own goroutine and a bounded write.
			_ = conn.SetWriteDeadline(time.Now().Add(dreamingStatusWriteTimeout))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(dreamingStatusChangedFrame)); err != nil {
				return
			}
		case <-readDone:
			return
		case <-r.Context().Done():
			return
		}
	}
}
