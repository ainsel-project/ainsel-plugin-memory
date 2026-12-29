package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// pluginID is this plugin's registration id — the hub knows it by no other name, and
// it is the segment the credential mint and the plugin-context lookup are addressed at.
const pluginID = "memory"

// hubTimeout is the ceiling on one hub call. A plugin's request usually comes from
// the console through the hub, so a hub that has stopped answering has to be given up
// on by the caller — nothing else is going to notice it hanging.
const hubTimeout = 10 * time.Second

// Client calls the hub on behalf of the plugin: the same API the console uses, with
// the credential the hub handed this request.
//
// A nil Client is a valid one — it means there is no hub to call, which is how a
// plugin started outside the cluster looks. Callers check for nil and skip the call;
// calling through a nil Client is a bug, not a slow path.
type Client struct {
	// BaseURL is the hub's address, from HUB_URL: http://hub:8080 inside
	// the cluster, where the plugin and the hub share a namespace.
	BaseURL string

	// HTTP is the transport. It carries a timeout, so a call cannot outlive the
	// patience of whoever is waiting on the plugin.
	HTTP *http.Client

	// The plugin's own credential, minted once and reused by the background work —
	// the re-apply loop — which has no caller's credential to carry. Zero until the
	// first mint; bgMu guards it because the loop and a request goroutine can both
	// ask for it.
	bgMu   sync.Mutex
	bgCred string
	bgExp  time.Time
}

// NewClient builds the client for a hub's address. An empty address means there is
// no hub — the plugin is on its own — and no client comes back, which is how every
// caller learns to skip the call instead of failing it.
func NewClient(baseURL string) *Client {
	if baseURL == "" {
		return nil
	}
	return &Client{
		BaseURL: baseURL,
		HTTP:    &http.Client{Timeout: hubTimeout},
	}
}

// StatusError is the hub answering with a status that is not a success. The code is
// the part worth having: "you may not see this" and "the hub is down" are different
// answers, and a plugin has to be able to tell them apart.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("hub returned %d", e.Code)
}

// GetJSON gets one path from the hub's API and decodes the JSON it answers with into
// out. The credential is the one that came with the request, sent as a bearer token,
// so the hub sees exactly what the caller behind it would have — no more. An empty
// credential sends no Authorization header, which is a call the hub will refuse.
//
// Anything the hub answers with that is not a success comes back as a *StatusError;
// a hub that cannot be reached, or that answers with something that is not the JSON it
// promised, comes back as a plain error. out may be nil to check reachability only.
func (c *Client) GetJSON(ctx context.Context, credential, path string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, credential, path, query, nil, out)
}

// PostJSON posts a body to one path of the hub's API and decodes the JSON the hub
// answers with into out. The body is sent as JSON; a nil body posts nothing, which is
// what an endpoint that takes none wants.
//
// The same credential rules and the same error shapes apply as on GetJSON — the verb is
// not a licence: the credential is still the caller's, and a lookup made with the
// plugin's own identity here would answer an operator's question with everything the
// plugin may see. out may be nil when the answer is only the status.
func (c *Client) PostJSON(ctx context.Context, credential, path string, body, out any) error {
	return c.do(ctx, http.MethodPost, credential, path, nil, body, out)
}

// PutJSON sends a full-list update to one path of the hub's API and decodes the reply.
// AInsel's agent-image update is a full-list replace: the body carries the whole list
// of what stays, and a field the body leaves out is left alone — so every caller of
// this sends the list it read, changed, and never a partial guess. The credential
// rules and error shapes are the same as on GetJSON.
func (c *Client) PutJSON(ctx context.Context, credential, path string, body, out any) error {
	return c.do(ctx, http.MethodPut, credential, path, nil, body, out)
}

// DeleteJSON deletes one resource on the hub's API and checks the reply. It sends no
// body: the hub's DELETE routes address what they remove in the path, and a body they
// do not define is a body this client does not invent.
//
// The credential rules and error shapes are the same as on GetJSON — a refusal comes
// back as a *StatusError, so a caller can still tell "you may not do this" from "that
// is not there" from "the hub is down".
func (c *Client) DeleteJSON(ctx context.Context, credential, path string, out any) error {
	return c.do(ctx, http.MethodDelete, credential, path, nil, nil, out)
}

// BackgroundCredential returns the plugin's own credential for work no user started —
// the re-apply loop. It is minted from the plugin's registration (no caller behind it)
// and cached until it nears expiry, so a loop pass costs one mint rather than one per
// hub call.
//
// This is the plugin's identity, not a caller's: the hub answers with what the plugin
// may see, which is every agent. Only background work may use it; a request from a
// person is served with that person's credential, as everywhere else in this plugin.
func (c *Client) BackgroundCredential(ctx context.Context) (string, error) {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()

	if c.bgCred != "" && time.Until(c.bgExp) > 30*time.Second {
		return c.bgCred, nil
	}

	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	// The mint carries no credential on purpose: it is the plugin's own identity,
	// authenticated by its registration with the hub, not by a caller's token.
	if err := c.do(ctx, http.MethodPost, "", "/api/internal/plugins/"+pluginID+"/credentials", nil, nil, &res); err != nil {
		return "", err
	}
	if res.Token == "" {
		return "", fmt.Errorf("hub: credential mint returned no token")
	}
	c.bgCred, c.bgExp = res.Token, res.ExpiresAt
	return c.bgCred, nil
}

// do is every verb behind one shape: build the request, send it with the credential,
// and turn the answer into either a decoded body or an error.
func (c *Client) do(ctx context.Context, method, credential, path string, query url.Values, body, out any) error {
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return fmt.Errorf("hub base URL %q: %w", c.BaseURL, err)
	}
	// Joining rather than concatenating keeps a base URL that carries a path
	// prefix intact, and a path or query that needs escaping arrives as asked.
	target := base.JoinPath(path)
	target.RawQuery = query.Encode()

	// A posted body is marshalled here rather than by the caller: the hub speaks
	// JSON, and a caller that had to marshal itself would only be repeating this.
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("hub request body for %s: %w", path, err)
		}
		payload = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), payload)
	if err != nil {
		return fmt.Errorf("hub request for %s: %w", path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}

	res, err := c.HTTP.Do(req)
	if err != nil {
		// The text of a transport error names the URL, which is the hub's address
		// and the path — never the credential, which travels in a header.
		return fmt.Errorf("hub request for %s: %w", path, err)
	}
	defer func() { _ = res.Body.Close() }()

	// 2xx is the success band, not 200 alone: an API that answers 204 or 206 is
	// still answering.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &StatusError{Code: res.StatusCode}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("hub response for %s: %w", path, err)
	}
	return nil
}
