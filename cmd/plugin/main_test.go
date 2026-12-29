package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestMem0ClientIsThereOrIsNot pins the one rule the tools depend on: an unset MEM0_URL
// leaves the plugin with no mem0 at all rather than a client pointed at nothing. The
// handlers answer that case with "mem0 is not configured", which says what is missing; a
// client built on an empty address would answer with a malformed-URL error instead, about
// a server nobody configured.
func TestMem0ClientIsThereOrIsNot(t *testing.T) {
	if got := mem0Client("", ""); got != nil {
		t.Errorf("mem0Client(\"\") = %+v, want no client", got)
	}

	c := mem0Client("http://mem0.ainsel.svc:8080", "mk_test")
	if c == nil {
		t.Fatal("mem0Client with an address returned no client")
	}
	if c.BaseURL != "http://mem0.ainsel.svc:8080" {
		t.Errorf("BaseURL = %q, want the address MEM0_URL names", c.BaseURL)
	}
	if c.APIKey != "mk_test" {
		t.Error("APIKey is empty, want the token MEM0_API_KEY carries")
	}
	// The client's own ceiling, not one the caller has to remember to set: an agent is
	// waiting on the answer.
	if c.HTTP == nil || c.HTTP.Timeout <= 0 {
		t.Errorf("HTTP client = %+v, want one with a timeout on it", c.HTTP)
	}

	// A mem0 that asks for no token is served by an empty MEM0_API_KEY: no header goes
	// out, rather than an empty bearer one.
	if c := mem0Client("http://mem0:8080", ""); c == nil || c.APIKey != "" {
		t.Errorf("mem0Client with no key = %+v, want a client with no key", c)
	}
}

// TestWriteTimeoutFitsTheLongestToolCall is the ceiling's arithmetic rather than a taste. A
// tools/call can stack three legs of 10 s on one request — the credential resolved at the
// hub, the visibility check at the hub, the mem0 call — each capped at 10 s by its own
// client. A response ceiling at that sum cuts the request exactly at the boundary, so the
// client gets a transport error for an answer that was on its way. It has to sit above the
// sum, and stay bounded: a response that will never arrive is not worth a held connection.
func TestWriteTimeoutFitsTheLongestToolCall(t *testing.T) {
	// internal/hub and internal/mem0 each put a 10 s ceiling on one call.
	const leg = 10 * time.Second
	const longestCall = 3 * leg

	if writeTimeout <= longestCall {
		t.Errorf("writeTimeout = %s, want more than the %s a slow hub and mem0 stack on one call",
			writeTimeout, longestCall)
	}
	if writeTimeout > 4*longestCall {
		t.Errorf("writeTimeout = %s, want a bounded ceiling, not a request held indefinitely", writeTimeout)
	}
}

// TestResolveDataDir is the fallback the chart never uses: DATA_DIR is /data on the volume,
// and a plugin started outside the cluster still has somewhere to keep its log.
func TestResolveDataDir(t *testing.T) {
	if got := resolveDataDir(""); got != defaultDataDir {
		t.Errorf("resolveDataDir(\"\") = %q, want %q", got, defaultDataDir)
	}
	if got := resolveDataDir("/data"); got != "/data" {
		t.Errorf("resolveDataDir(\"/data\") = %q, want it kept", got)
	}
	// The default is a directory the store can actually be opened in — the same call
	// main makes, against a directory of the test's own.
	dir := filepath.Join(t.TempDir(), "nested", "data")
	if got := resolveDataDir(dir); got != dir {
		t.Errorf("resolveDataDir(%q) = %q, want it kept", dir, got)
	}
}
