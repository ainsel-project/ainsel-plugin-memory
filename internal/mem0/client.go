// Package mem0 is the plugin's one way to talk to the mem0 REST server: store a
// memory, search memories, list them. Everything the plugin knows about mem0's wire
// format lives here, so the tools above it deal in memories rather than JSON.
package mem0

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// mem0Timeout is the ceiling on one mem0 call. Every agent tool call goes through
// mem0, and the agent is waiting on the answer: a mem0 that has stopped answering
// has to be given up on by the client, because nothing else is going to notice the
// call hanging. 10 s is the budget the tools promise their callers.
const mem0Timeout = 10 * time.Second

// maxResponseBytes caps how much of one mem0 answer is read. The ceiling above
// bounds how long a call may take; this bounds what a call can put in memory — a
// server (or a proxy answering in its place) that streams hundreds of megabytes
// fails here instead of arriving in full on a path that carries tens of memories.
// Generous relative to any real page: the tools ask for at most a hundred.
const maxResponseBytes = 16 << 20

// Memory is one stored memory as mem0 returns it. The timestamps are pointers
// because a memory straight from Add may not carry them yet, and the score is a
// pointer because only a search result has one — a listed or added memory has no
// relevance, which is not the same as a relevance of zero.
type Memory struct {
	ID        string         `json:"id"`
	Memory    string         `json:"memory"`
	UserID    string         `json:"user_id"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	CreatedAt *time.Time     `json:"created_at,omitempty"`
	UpdatedAt *time.Time     `json:"updated_at,omitempty"`
	Score     *float64       `json:"score,omitempty"`
}

// Entity is one aggregate row from mem0's /entities endpoint. TotalMemories is
// the number of stored memories for the entity, without returning any memory
// bodies.
type Entity struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	TotalMemories int    `json:"total_memories"`
}

// Client calls a self-hosted mem0 REST server (or any API with the same shape:
// AInsel's docs/adding-memory.md is the contract). The key is optional — a mem0
// inside the cluster may not ask for one — and an empty one sends no Authorization
// header at all rather than an empty bearer.
type Client struct {
	// BaseURL is the mem0 server's address, e.g. http://mem0.ainsel.svc:8080.
	// A path prefix in it is kept; the endpoint paths join onto it.
	BaseURL string

	// APIKey is the optional bearer token.
	APIKey string

	// HTTP is the transport. It is not what bounds a call: the ceiling is put on the
	// request by every call, so it holds whatever timeout the transport has (or
	// lacks). A shorter one on the transport still cuts a call off earlier.
	HTTP *http.Client

	// callTimeout overrides the ceiling for one call. New sets it to mem0Timeout;
	// zero — a Client built as a struct literal — and anything looser mean the
	// ceiling, and only a tighter value lowers it. See timeout.
	callTimeout time.Duration
}

// New builds the client for a mem0 server. A nil HTTP client gets the default one
// with the 10 s timeout; one that is passed in is used as given, which is how a
// caller with its own transport — or a test that will not wait out 10 s — narrows it.
// Either way the call ceiling is recorded on the client, so a caller that hands in a
// client with no Timeout of its own is not thereby handed an unbounded mem0 call.
func New(baseURL, apiKey string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: mem0Timeout}
	}
	return &Client{BaseURL: baseURL, APIKey: apiKey, HTTP: hc, callTimeout: mem0Timeout}
}

// timeout resolves the ceiling for one call: a tighter override when there is one,
// the 10 s budget otherwise. The budget is a maximum, not a suggestion, so a looser
// override is ignored rather than obeyed — an agent tool promised its caller an
// answer inside the budget, and nothing else in the plugin will notice a mem0 call
// that never returns.
func (c *Client) timeout() time.Duration {
	if c.callTimeout > 0 && c.callTimeout < mem0Timeout {
		return c.callTimeout
	}
	return mem0Timeout
}

// StatusError is mem0 answering with a status that is not a success. The code is the
// part worth having: an unreachable server arrives as a plain transport error, so a
// StatusError means mem0 was reached and said no — "mem0 unreachable" and "mem0
// refused" stay distinguishable for the caller's error text and activity row.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("mem0 returned %d", e.Code)
}

// message is one entry of the messages array the store endpoint takes. The content
// is what mem0's LLM distills facts from; the role is always "user" because it is
// the plugin handing the agent's text over, not a conversation.
type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Add stores one piece of content as a memory for the given user_id — which, for
// every caller in this plugin, is the calling agent's id (ruling M1). The metadata
// travels with the memory; nil metadata is omitted rather than sent as null. The
// memories mem0 created (it may distill one text into several) come back.
func (c *Client) Add(ctx context.Context, userID, content string, metadata map[string]any) ([]Memory, error) {
	body := struct {
		Messages []message      `json:"messages"`
		UserID   string         `json:"user_id"`
		Metadata map[string]any `json:"metadata,omitempty"`
	}{
		Messages: []message{{Role: "user", Content: content}},
		UserID:   userID,
		Metadata: metadata,
	}
	return c.do(ctx, http.MethodPost, "/memories", nil, body)
}

// Search is the semantic lookup: the top_k memories for this user closest to the
// query, each with its relevance score.
func (c *Client) Search(ctx context.Context, userID, query string, topK int) ([]Memory, error) {
	body := struct {
		Query  string `json:"query"`
		UserID string `json:"user_id"`
		TopK   *int   `json:"top_k,omitempty"`
	}{
		Query:  query,
		UserID: userID,
	}
	// A top_k that is not a count is not sent. 0 and -5 are not small page sizes: they
	// ask the server for a page of nothing, and a FastAPI server tends to answer a
	// negative one with a 422 that arrives here as an opaque "mem0 returned 422".
	// Asking with the parameter absent is the honest form of "the caller did not say".
	if topK > 0 {
		body.TopK = &topK
	}
	return c.do(ctx, http.MethodPost, "/search", nil, body)
}

// MaxListAll is the limit the dream reads ask for: every memory an agent has, in one
// list, so a dream pass sees the whole store rather than a page of it. It is still
// bounded by maxResponseBytes, which is the cap that holds for any list.
const MaxListAll = 1000

// ErrInvalidID is returned by Get, Update and Delete for an id that cannot name one
// memory: empty, "." or "..". Such an id would be cleaned into a different route
// (the bulk /memories route, or the server root), so it is refused before any request
// is made. Ids come from LLM tool arguments, so the tools report this error as-is.
var ErrInvalidID = errors.New("mem0 memory id is empty or a dot segment")

// Get reads one stored memory by id. An unknown id is a *StatusError carrying 404.
func (c *Client) Get(ctx context.Context, id string) (Memory, error) {
	path, err := memoryPath(id)
	if err != nil {
		return Memory{}, err
	}
	var m Memory
	err = c.doOne(ctx, http.MethodGet, path, nil, &m)
	return m, err
}

// Update rewrites one stored memory's text in place. mem0 answers with the updated
// memory; a blank text is a 422 and an unknown id a 404, both as *StatusError.
func (c *Client) Update(ctx context.Context, id, text string) (Memory, error) {
	body := struct {
		Text string `json:"text"`
	}{Text: text}
	path, err := memoryPath(id)
	if err != nil {
		return Memory{}, err
	}
	var m Memory
	err = c.doOne(ctx, http.MethodPut, path, body, &m)
	return m, err
}

// Delete removes one stored memory. Only the status of mem0's answer matters here, so
// the body is not read.
func (c *Client) Delete(ctx context.Context, id string) error {
	path, err := memoryPath(id)
	if err != nil {
		return err
	}
	return c.doOne(ctx, http.MethodDelete, path, nil, nil)
}

// memoryPath is the route for one memory. The id is escaped as one path segment, so an
// id holding a slash cannot reach a different route; an id that cannot name a memory at
// all is refused as ErrInvalidID rather than sent.
func memoryPath(id string) (string, error) {
	if id == "" || id == "." || id == ".." {
		return "", fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return "/memories/" + url.PathEscape(id), nil
}

// List returns up to limit stored memories for this user, in whatever order mem0 answers
// with. The plugin passes that order through: nothing here sorts a memory to the front,
// and nothing here promises mem0 did.
func (c *Client) List(ctx context.Context, userID string, limit int) ([]Memory, error) {
	query := url.Values{"user_id": {userID}}
	// As in Search: a limit that is not a count goes absent rather than on the wire,
	// so the server's own default answers instead of a rejection nobody can read.
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	return c.do(ctx, http.MethodGet, "/memories", query, nil)
}

// MemoryCounts returns the number of memories mem0 holds for each user entity.
// AInsel agents are mem0 user_ids, so agent entity rows do not belong in the
// result. The aggregate /entities route supplies the counts without listing
// every memory's content.
func (c *Client) MemoryCounts(ctx context.Context) (map[string]int, error) {
	var entities []Entity
	err := c.call(ctx, http.MethodGet, "/entities", nil, nil, func(r io.Reader, status int) error {
		raw, err := readCapped(r, status, "/entities")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &entities); err != nil {
			return fmt.Errorf("mem0 response for /entities (HTTP %d): %w", status, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	for _, entity := range entities {
		if entity.Type == "user" {
			counts[entity.ID] = entity.TotalMemories
		}
	}
	return counts, nil
}

// do is the list-shaped calls: send the request and decode the answer as memories.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) ([]Memory, error) {
	var list []Memory
	err := c.call(ctx, method, path, query, body, func(r io.Reader, status int) error {
		var err error
		list, err = decodeMemories(r, status, path)
		return err
	})
	return list, err
}

// doOne is the single-memory calls: send the request and decode one memory object
// into out. A nil out means the caller does not read the answer (delete), so the body
// is not read at all. The request building, key, ceiling and size cap are call's, so
// a one-memory call is bounded exactly as a list call is.
func (c *Client) doOne(ctx context.Context, method, path string, body, out any) error {
	return c.call(ctx, method, path, nil, body, func(r io.Reader, status int) error {
		if out == nil {
			return nil
		}
		raw, err := readCapped(r, status, path)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("mem0 response for %s (HTTP %d): %w", path, status, err)
		}
		return nil
	})
}

// call is the one place a request leaves the client: it builds the request, sends it
// with the key if there is one, rejects a non-2xx answer as a StatusError, and hands
// a successful body to read. The body is only valid inside read, because the request
// context (and so the ceiling) ends when call returns.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any, read func(io.Reader, int) error) error {
	// The ceiling goes on the request rather than only on the default HTTP client:
	// the injectable transport is the plan's, but a caller that brings a client with
	// no Timeout — a shared transport client, one built off http.DefaultTransport —
	// must not thereby get a mem0 call that never gives up. A transport with a
	// shorter timeout still wins, because the earlier deadline is the one that fires.
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return fmt.Errorf("mem0 base URL %q: %w", c.BaseURL, err)
	}
	// Joining rather than concatenating keeps a base URL that carries a path
	// prefix intact, and a path or query that needs escaping arrives as asked.
	target := base.JoinPath(path)
	if query != nil {
		target.RawQuery = query.Encode()
	}

	// A posted body is marshalled here rather than by the caller: mem0 speaks
	// JSON, and a caller that had to marshal itself would only be repeating this.
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("mem0 request body for %s: %w", path, err)
		}
		payload = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), payload)
	if err != nil {
		return fmt.Errorf("mem0 request for %s: %w", path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	res, err := c.HTTP.Do(req)
	if err != nil {
		// The text of a transport error names the URL — the mem0 address and the
		// path — never the key, which travels in a header.
		return fmt.Errorf("mem0 request for %s: %w", path, err)
	}
	defer func() { _ = res.Body.Close() }()

	// 2xx is the success band, not 200 alone: a server that answers 201 on create
	// (mem0 does) or 204 on an empty result is still answering.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &StatusError{Code: res.StatusCode}
	}
	return read(res.Body, res.StatusCode)
}

// readCapped reads one answer body up to maxResponseBytes. One byte more than the
// cap means the cap: reading stops at the limit, so "filled it exactly" and "there was
// more" have to be told apart by length.
func readCapped(r io.Reader, status int, path string) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mem0 response for %s (HTTP %d): %w", path, status, err)
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("mem0 response for %s (HTTP %d): larger than the %d MiB response cap", path, status, maxResponseBytes>>20)
	}
	return raw, nil
}

// decodeMemories reads a list of memories off the wire. The mem0 API answers a
// memory list in two shapes depending on the deployment — a bare JSON array, and an
// object whose "results" field holds the array — and both arrive from real servers,
// so both are accepted here. An empty body is an empty list, not a failure.
//
// An object is only accepted when it actually carries "results" — a bare array or
// an empty body are the other valid answers, anything else is a failure. A body that
// has drifted to another envelope — {"memories":[…]}, a paginated wrapper, an error
// payload served on a 200 — would otherwise decode to "no memories", which is
// indistinguishable downstream from an agent that genuinely has nothing stored: the
// console would say nothing and the activity row would record result_count = 0.
// Shape drift has to arrive as an error, because "the server changed shape" is an
// answer and "this agent remembers nothing" is a different one. The status and the
// path go into the text, so a failure names the call it came from.
func decodeMemories(r io.Reader, status int, path string) ([]Memory, error) {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("mem0 response for %s (HTTP %d): %s", path, status, fmt.Sprintf(format, args...))
	}
	raw, err := readCapped(r, status, path)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '{' {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, fail("%v", err)
		}
		results, ok := envelope["results"]
		if !ok {
			return nil, fail("JSON object without a %q field, which is not a memory list", "results")
		}
		// "results": null is an explicit empty list; anything else that is not a
		// list of memories is a shape the client does not know.
		var list []Memory
		if err := json.Unmarshal(results, &list); err != nil {
			return nil, fail("%v", err)
		}
		return list, nil
	}
	var list []Memory
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, fail("%v", err)
	}
	return list, nil
}
