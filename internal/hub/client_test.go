package hub

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestNewClient checks the two states the hub can be in for a plugin: there is
// one to talk to, or there is not. An empty HUB_URL — a plugin run on its own,
// outside the cluster — gives no client at all, which is how every caller learns
// to skip the call instead of failing.
func TestNewClient(t *testing.T) {
	if c := NewClient(""); c != nil {
		t.Errorf("NewClient(\"\") = %+v, want nil (hub calls disabled)", c)
	}

	c := NewClient("http://hub:8080")
	if c == nil {
		t.Fatal("NewClient with a base URL returned nil")
	}
	if c.BaseURL != "http://hub:8080" {
		t.Errorf("BaseURL = %q, want %q", c.BaseURL, "http://hub:8080")
	}
	if c.HTTP == nil {
		t.Fatal("HTTP is nil, want a client")
	}
	// A plugin's request is on the hub's hot path: a hung hub has to give up on
	// its own, because nothing else is going to cancel the call.
	if want := 10 * time.Second; c.HTTP.Timeout != want {
		t.Errorf("HTTP.Timeout = %s, want %s", c.HTTP.Timeout, want)
	}
}

// recordedRequest is what the fake hub saw, so the test can assert on the call
// rather than only on the answer.
type recordedRequest struct {
	auth        string
	method      string
	path        string
	query       url.Values
	contentType string
	body        string
}

// hubStub answers with the body and status the case asked for and records the
// request it answered.
func hubStub(t *testing.T, status int, body string) (*Client, *recordedRequest) {
	t.Helper()

	rec := &recordedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec.auth = r.Header.Get("Authorization")
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.query = r.URL.Query()
		rec.contentType = r.Header.Get("Content-Type")
		rec.body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	return NewClient(srv.URL), rec
}

// TestGetJSON checks the call the plugin makes back to the hub: the credential
// goes out as a bearer token, the path and query arrive as given, and a 2xx body
// is decoded into the caller's type.
func TestGetJSON(t *testing.T) {
	c, rec := hubStub(t, http.StatusOK, `{"value":"hi"}`)

	var out struct {
		Value string `json:"value"`
	}
	err := c.GetJSON(context.Background(), "ainselp_token", "/api/v1/invocations",
		url.Values{"agent": {"ops agent"}, "limit": {"1"}}, &out)
	if err != nil {
		t.Fatalf("GetJSON: %v", err)
	}

	if out.Value != "hi" {
		t.Errorf("decoded value = %q, want %q", out.Value, "hi")
	}
	if want := "Bearer ainselp_token"; rec.auth != want {
		t.Errorf("Authorization = %q, want %q", rec.auth, want)
	}
	if want := "/api/v1/invocations"; rec.path != want {
		t.Errorf("path = %q, want %q", rec.path, want)
	}
	if got := rec.query.Get("agent"); got != "ops agent" {
		t.Errorf("query agent = %q, want %q", got, "ops agent")
	}
	if got := rec.query.Get("limit"); got != "1" {
		t.Errorf("query limit = %q, want %q", got, "1")
	}
}

// TestGetJSONNoCredential checks the case a plugin hits when it is called without
// a user behind it: there is no credential to send, so no Authorization header
// goes out rather than a "Bearer " with nothing after it.
func TestGetJSONNoCredential(t *testing.T) {
	c, rec := hubStub(t, http.StatusOK, `{}`)

	if err := c.GetJSON(context.Background(), "", "/api/v1/invocations", nil, new(struct{})); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
	if rec.auth != "" {
		t.Errorf("Authorization = %q, want no header", rec.auth)
	}
}

// TestGetJSONWithoutOut checks that a caller who only wants to know whether the
// hub answers can pass no out at all and still get the status checked.
func TestGetJSONWithoutOut(t *testing.T) {
	c, _ := hubStub(t, http.StatusOK, `{"value":"hi"}`)

	if err := c.GetJSON(context.Background(), "ainselp_token", "/api/v1/invocations", nil, nil); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
}

// TestGetJSONStatusError checks that a hub which answers with a failure is
// reported as one, and as which one: a plugin has to tell "you may not see this"
// from "the hub is down", and the status code is the only thing that says.
func TestGetJSONStatusError(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "forbidden", status: http.StatusForbidden},
		{name: "not found", status: http.StatusNotFound},
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "server error", status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := hubStub(t, tt.status, `{"error":"no"}`)

			err := c.GetJSON(context.Background(), "ainselp_token", "/api/v1/invocations", nil, new(struct{}))
			if err == nil {
				t.Fatal("GetJSON returned no error for a non-2xx answer")
			}
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("error = %v, want a *StatusError", err)
			}
			if se.Code != tt.status {
				t.Errorf("Code = %d, want %d", se.Code, tt.status)
			}
			// The credential is a token. It has no business being in a string
			// that a handler may well print or return.
			if strings.Contains(err.Error(), "ainselp_token") {
				t.Errorf("error %q leaks the credential", err)
			}
		})
	}
}

// TestGetJSONBadBody checks a hub that answers 200 with something that is not
// the JSON it promised: an error, and not a *StatusError, because the status
// said the request was fine.
func TestGetJSONBadBody(t *testing.T) {
	c, _ := hubStub(t, http.StatusOK, `<html>not json</html>`)

	err := c.GetJSON(context.Background(), "ainselp_token", "/api/v1/invocations", nil, new(struct{}))
	if err == nil {
		t.Fatal("GetJSON returned no error for a body that is not JSON")
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v, want something other than a *StatusError", err)
	}
}

// TestGetJSONUnreachable checks a hub that is not there at all — the hub scaled
// to zero, the Service name is wrong — as an error rather than a panic or a
// blocked caller.
func TestGetJSONUnreachable(t *testing.T) {
	c := NewClient("http://127.0.0.1:1")

	err := c.GetJSON(context.Background(), "ainselp_token", "/api/v1/invocations", nil, new(struct{}))
	if err == nil {
		t.Fatal("GetJSON returned no error against an unreachable hub")
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v, want a transport error", err)
	}
}

// TestGetJSONCancelled checks that the caller's context is honoured: a request
// the client gives up on stops the hub call instead of running on behind it.
func TestGetJSONCancelled(t *testing.T) {
	c, _ := hubStub(t, http.StatusOK, `{}`)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.GetJSON(ctx, "ainselp_token", "/api/v1/invocations", nil, new(struct{})); err == nil {
		t.Fatal("GetJSON returned no error against a cancelled context")
	}
}

// TestPostJSON checks the write verb on the same rules as the read one: the caller's
// credential as the bearer, the body out as JSON with the content type that says so, and
// the answer decoded. This is the call the visibility lookup makes —
// POST /api/v1/plugin-context/visible.
func TestPostJSON(t *testing.T) {
	c, rec := hubStub(t, http.StatusOK, `{"visible":["a-1"]}`)

	var out struct {
		Visible []string `json:"visible"`
	}
	err := c.PostJSON(context.Background(), "ainselp_token", "/api/v1/plugin-context/visible",
		map[string]any{"resourceType": "agent", "names": []string{"a-1", "a-2"}}, &out)
	if err != nil {
		t.Fatalf("PostJSON: %v", err)
	}

	if len(out.Visible) != 1 || out.Visible[0] != "a-1" {
		t.Errorf("decoded visible = %v, want [a-1]", out.Visible)
	}
	if want := "Bearer ainselp_token"; rec.auth != want {
		t.Errorf("Authorization = %q, want %q", rec.auth, want)
	}
	if rec.method != http.MethodPost {
		t.Errorf("method = %q, want POST", rec.method)
	}
	if want := "/api/v1/plugin-context/visible"; rec.path != want {
		t.Errorf("path = %q, want %q", rec.path, want)
	}
	if rec.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", rec.contentType, "application/json")
	}
	if !strings.Contains(rec.body, `"resourceType":"agent"`) {
		t.Errorf("body = %q, want the posted JSON", rec.body)
	}
}

// TestPostJSONNilBody checks the bodyless post — the shape a create or a mint that takes
// nothing sends. Nothing is posted, and no content type claims a body that is not there.
func TestPostJSONNilBody(t *testing.T) {
	c, rec := hubStub(t, http.StatusOK, `{}`)

	if err := c.PostJSON(context.Background(), "ainselp_token", "/api/v1/thing", nil, new(struct{})); err != nil {
		t.Fatalf("PostJSON: %v", err)
	}
	if rec.body != "" {
		t.Errorf("body = %q, want nothing posted", rec.body)
	}
	if rec.contentType != "" {
		t.Errorf("Content-Type = %q, want none for a bodyless post", rec.contentType)
	}
}

// TestPostJSONNoCredential is the read rule again on the write verb: no credential means
// no Authorization header at all, which is a call the hub answers 401.
func TestPostJSONNoCredential(t *testing.T) {
	c, rec := hubStub(t, http.StatusOK, `{}`)

	if err := c.PostJSON(context.Background(), "", "/api/v1/plugin-context/visible", map[string]any{}, new(struct{})); err != nil {
		t.Fatalf("PostJSON: %v", err)
	}
	if rec.auth != "" {
		t.Errorf("Authorization = %q, want no header", rec.auth)
	}
}

// TestPostJSONStatusError checks a refused write reads the same as a refused read: the
// status is what a caller branches on, and it arrives as a *StatusError.
func TestPostJSONStatusError(t *testing.T) {
	c, _ := hubStub(t, http.StatusForbidden, `{"error":"no"}`)

	err := c.PostJSON(context.Background(), "ainselp_token", "/api/v1/plugin-context/visible", map[string]any{}, new(struct{}))
	if err == nil {
		t.Fatal("PostJSON returned no error for a non-2xx answer")
	}
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a *StatusError", err)
	}
	if se.Code != http.StatusForbidden {
		t.Errorf("Code = %d, want %d", se.Code, http.StatusForbidden)
	}
	if strings.Contains(err.Error(), "ainselp_token") {
		t.Errorf("error %q leaks the credential", err)
	}
}

// TestDeleteJSON checks the verb the skill unassignment needs: the credential as the
// bearer, the path as addressed, and no body — the route says what it removes in the path,
// and a body it does not define is a body this client does not invent.
func TestDeleteJSON(t *testing.T) {
	c, rec := hubStub(t, http.StatusNoContent, ``)

	if err := c.DeleteJSON(context.Background(), "ainselp_token", "/api/v1/skills/memory-usage/assignments/a-1", nil); err != nil {
		t.Fatalf("DeleteJSON: %v", err)
	}
	if rec.method != http.MethodDelete {
		t.Errorf("method = %q, want DELETE", rec.method)
	}
	if want := "/api/v1/skills/memory-usage/assignments/a-1"; rec.path != want {
		t.Errorf("path = %q, want %q", rec.path, want)
	}
	if want := "Bearer ainselp_token"; rec.auth != want {
		t.Errorf("Authorization = %q, want %q", rec.auth, want)
	}
	if rec.body != "" {
		t.Errorf("body = %q, want nothing sent", rec.body)
	}
	if rec.contentType != "" {
		t.Errorf("Content-Type = %q, want none for a bodyless delete", rec.contentType)
	}
}

// TestDeleteJSONNoCredential is the read rule again on the last verb: no credential means
// no Authorization header, which is a call the hub answers 401.
func TestDeleteJSONNoCredential(t *testing.T) {
	c, rec := hubStub(t, http.StatusNoContent, ``)

	if err := c.DeleteJSON(context.Background(), "", "/api/v1/skills/memory-usage/assignments/a-1", nil); err != nil {
		t.Fatalf("DeleteJSON: %v", err)
	}
	if rec.auth != "" {
		t.Errorf("Authorization = %q, want no header", rec.auth)
	}
}

// TestDeleteJSONStatusError checks a refused unassignment reads like every other refusal:
// the status is what the caller branches on — a 403 (the plugin may not write that agent)
// and a 404 (no such skill or agent) are different answers, and both must arrive as codes.
func TestDeleteJSONStatusError(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		c, _ := hubStub(t, status, `{"error":"no"}`)

		err := c.DeleteJSON(context.Background(), "ainselp_token", "/api/v1/skills/memory-usage/assignments/a-1", nil)
		if err == nil {
			t.Fatalf("DeleteJSON returned no error for %d", status)
		}
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("error = %v, want a *StatusError", err)
		}
		if se.Code != status {
			t.Errorf("Code = %d, want %d", se.Code, status)
		}
		if strings.Contains(err.Error(), "ainselp_token") {
			t.Errorf("error %q leaks the credential", err)
		}
	}
}

// TestStatusErrorMessage checks the text a caller sees when it does not dig the
// code out of the error: it names the status the hub answered with, and nothing
// else — in particular not the credential.
func TestStatusErrorMessage(t *testing.T) {
	err := error(&StatusError{Code: http.StatusForbidden})
	if msg := err.Error(); !strings.Contains(msg, "403") {
		t.Errorf("Error() = %q, want it to name status 403", msg)
	}
	if msg := err.Error(); strings.Contains(msg, "ainselp") || strings.Contains(msg, "Bearer") {
		t.Errorf("Error() = %q, want no credential in it", msg)
	}
}
