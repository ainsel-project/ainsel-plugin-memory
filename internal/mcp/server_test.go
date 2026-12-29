package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// rpcError is the JSON-RPC error object, reported instead of a result when the
// server rejects a request.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcMessage is one JSON-RPC 2.0 reply, of the kind both the plain-JSON and the
// SSE form of a streamable-HTTP response carry.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      float64         `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// call posts one JSON-RPC request to the endpoint and returns the reply whose
// id matches. The streamable-HTTP transport answers with either a bare JSON
// body or an SSE stream whose data lines carry the messages, so both shapes are
// unwrapped here rather than assumed.
func call(t *testing.T, url string, id int, method string, params any) rpcMessage {
	return callWith(t, nil, url, id, method, params)
}

// callWith is call with headers on the request — which is how a caller that
// reached the plugin through the hub is simulated: the hub leaves the caller's
// context on the request the transport builds its tool context from.
func callWith(t *testing.T, header http.Header, url string, id int, method string, params any) rpcMessage {
	t.Helper()

	msg := rpcWith(t, header, url, id, method, params)
	if msg.Error != nil {
		t.Fatalf("%s: jsonrpc error %d: %s", method, msg.Error.Code, msg.Error.Message)
	}
	return msg
}

// rpcWith is the request itself, with the JSON-RPC error left on the reply: a
// test that wants the refusal rather than the answer reads msg.Error instead of
// getting a t.Fatal on the way to it.
func rpcWith(t *testing.T, header http.Header, url string, id int, method string, params any) rpcMessage {
	t.Helper()

	payload := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for name, values := range header {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	// The transport negotiates on these two: it answers with JSON or with an
	// event stream, and a client that does not advertise both gets a 406.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", method, err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("post %s: status = %d, want 200 (body %q)", method, res.StatusCode, b)
	}

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read reply to %s: %v", method, err)
	}

	var messages []rpcMessage
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		// An event stream carries the messages one per "data:" line; event names,
		// ids, comments and blank separators carry no payload.
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var msg rpcMessage
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &msg); err != nil {
				t.Fatalf("decode reply line %q: %v", line, err)
			}
			messages = append(messages, msg)
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("read reply to %s: %v", method, err)
		}
	} else if trimmed := strings.TrimSpace(string(raw)); strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &messages); err != nil {
			t.Fatalf("decode reply batch %q: %v", raw, err)
		}
	} else {
		var msg rpcMessage
		if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
			t.Fatalf("decode reply %q: %v", raw, err)
		}
		messages = append(messages, msg)
	}
	if len(messages) == 0 {
		t.Fatalf("post %s: reply carried no JSON-RPC message (body %q)", method, raw)
	}

	// A stream may carry more than one message (a notification reply alongside
	// the response), so the one asked for is picked by id.
	msg := messages[0]
	for _, m := range messages {
		if int(m.ID) == id {
			msg = m
			break
		}
	}
	return msg
}

// callResult decodes the result of a successful request into v.
func callResult(t *testing.T, url string, id int, method string, params any, v any) {
	t.Helper()

	msg := call(t, url, id, method, params)
	if len(msg.Result) == 0 {
		t.Fatalf("%s: reply has no result (id %v)", method, msg.ID)
	}
	if err := json.Unmarshal(msg.Result, v); err != nil {
		t.Fatalf("%s: decode result: %v", method, err)
	}
}

// textContent pulls the first text item out of a tools/call result, which is
// where the greeting lives.
func textContent(t *testing.T, raw json.RawMessage) string {
	t.Helper()

	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool reported an error: %s", raw)
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("tool result content = %s, want one text item", raw)
	}
	return result.Content[0].Text
}

// TestMCPEndpoint walks the endpoint the way a client does — open the connection,
// ask what the plugin offers — over real HTTP rather than against the library's
// in-process transport, because what the plugin ships is the HTTP handler, mounting
// and all.
//
// No tool has been wired to mem0 or to a hub here, but all six are listed, and to nobody in
// particular: the requests below send no header at all, and the endpoint is built with
// no resolver. That is on purpose — the hub lists a plugin's tools with its own
// background identity and filters them by the manifest's mcp.audience, so an endpoint
// that demanded something of the caller before it would list would take the plugin's
// tools out of every list.
func TestMCPEndpoint(t *testing.T) {
	srv := httptest.NewServer(NewHandler("0.1.0", nil, nil, nil, nil, nil, nil, nil))
	t.Cleanup(srv.Close)
	url := srv.URL

	t.Run("initialize", func(t *testing.T) {
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		}
		callResult(t, url, 1, "initialize", map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "ainsel-plugin-memory-test", "version": "0.1.0"},
		}, &init)

		// The server identity is the plugin id — the same string the manifest carries
		// and the prefix AInsel puts on an operator's name for the tool.
		if init.ServerInfo.Name != "memory" {
			t.Errorf("serverInfo.name = %q, want %q", init.ServerInfo.Name, "memory")
		}
		if init.ServerInfo.Version != "0.1.0" {
			t.Errorf("serverInfo.version = %q, want %q", init.ServerInfo.Version, "0.1.0")
		}
		if init.ProtocolVersion == "" {
			t.Error("protocolVersion is empty, want a negotiated version")
		}
	})

	t.Run("tools/list names every tool the plugin registers", func(t *testing.T) {
		var listed struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		}
		callResult(t, url, 2, "tools/list", map[string]any{}, &listed)

		want := []string{
			"add_memory", "search_memories", "list_memories",
			"search_agent_memories", "list_agent_memories", "get_memory_activity",
			"get_dream_context", "list_dream_memories", "update_memory", "merge_memories", "delete_memories",
			"get_settings", "update_settings", "get_dreaming_status", "get_dreaming_metrics", "run_dreaming", "get_eligibility",
		}
		if len(listed.Tools) != len(want) {
			t.Fatalf("tools = %d %v, want %v", len(listed.Tools), listed.Tools, want)
		}
		// Listed, in whatever order the transport puts them out: what has to hold is
		// that all three are there and nothing else is, to a caller that brought nothing.
		got := map[string]bool{}
		for _, tool := range listed.Tools {
			got[tool.Name] = true
		}
		for _, name := range want {
			if !got[name] {
				t.Errorf("tools/list does not list %q: %v", name, listed.Tools)
			}
			delete(got, name)
		}
		for extra := range got {
			t.Errorf("tools/list lists %q, which is not one of the plugin's tools", extra)
		}

		// No agent tool takes an agent argument. Whose memory an agent's call touches comes
		// from the caller's credential and never from what the call claims, so a schema with
		// a user_id or agent property on it would be an invitation to try and read another
		// agent's memories. (The operator's tools name an agent on purpose — that is the
		// agent they ask about, and the hub decides whether they may read it.)
		agentTools := map[string]bool{"add_memory": true, "search_memories": true, "list_memories": true}
		for _, tool := range listed.Tools {
			props, _ := tool.InputSchema["properties"].(map[string]any)
			forbidden := []string{"user_id", "agent_id"}
			if agentTools[tool.Name] {
				forbidden = append(forbidden, "agent")
			}
			for _, name := range forbidden {
				if _, ok := props[name]; ok {
					t.Errorf("%s declares a %q argument; the caller's own id is the only one a tool may use",
						tool.Name, name)
				}
			}
		}
	})

	t.Run("a tool that is not registered is not answered", func(t *testing.T) {
		// A name this plugin has nothing for: it adds memories and reads them, and never
		// edits or forgets one. An endpoint that answered a tool it never listed would
		// be answering with something no manifest describes.
		msg := rpcWith(t, nil, url, 3, "tools/call", map[string]any{
			"name":      "delete_memory",
			"arguments": map[string]any{},
		})
		switch {
		case msg.Error != nil:
			t.Logf("refused as a jsonrpc error: %d %s", msg.Error.Code, msg.Error.Message)
		case len(msg.Result) > 0 && strings.Contains(string(msg.Result), `"isError":true`):
			t.Logf("refused as a tool error: %s", textContent(t, msg.Result))
		default:
			t.Errorf("tools/call for an unregistered tool succeeded: %s", msg.Result)
		}
	})
}
