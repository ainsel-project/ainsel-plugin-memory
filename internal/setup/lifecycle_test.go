package setup_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/reconcile"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// recordedCall is one request the fake hub answered, kept whole because the acceptance
// criterion is about what the plugin puts on the wire: the path it addresses and the body
// it sends.
type recordedCall struct {
	method string
	path   string
	body   string
}

// TestLifecycleNeverNamesEnabledSkillsOnTheWire is the acceptance pin. The hub at
// 530070a dropped AgentImage.spec.enabledSkills and moved skill grants onto agents; a
// client that still sends the field is accepted and ignored, which is the silent failure
// this change exists to end. So the pin is not "the skill lands" alone — it is that no
// request anywhere in the wizard's apply, the re-apply loop, or the remove names
// enabledSkills, in a path or in a body. One test over the whole lifecycle, so a
// regression in any of the three paths trips it.
//
// It also pins the two route keys the hub makes easy to get wrong: the assignment segment
// takes the agent's resource id, and the skill is addressed by its own id.
func TestLifecycleNeverNamesEnabledSkillsOnTheWire(t *testing.T) {
	var mu sync.Mutex
	var calls []recordedCall

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, recordedCall{method: r.Method, path: r.URL.Path, body: string(raw)})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/credentials"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":     "bg-token",
				"expiresAt": time.Now().Add(time.Hour).UTC(),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agents":
			// The agent as the hub lists it: id and display name unlike each other,
			// and holding no skill until the plugin grants one.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"id": "a-1", "name": "Alpha", "groupId": "g-1",
					"imageRef": map[string]any{"name": "img-1"},
				}},
				"total": 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agent-images/img-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "img-1", "displayName": "base image",
				"mcpServers": []map[string]any{{"name": "someone-elses"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/skills/"+setup.SkillName:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": setup.SkillName})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/plugin-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"groups": []map[string]any{{"id": "g-1"}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refresh-mcp"):
			_ = json.NewEncoder(w).Encode(map[string]any{"image": map[string]any{"tools": []any{}}})
		default:
			// The PUTs and DELETEs of the wiring, and anything else: accepted, with
			// an empty body, which every one of them answers with.
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	hub := setup.NewHub(hubpkg.NewClient(srv.URL))
	if hub == nil {
		t.Fatal("setup.NewHub returned nil for a hub that is there")
	}
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	// The wizard's apply: the image write and the skill grant.
	if _, outcomes, err := setup.Apply(ctx, hub, store, "tok", setup.Input{AgentIDs: []string{"a-1"}}, []string{"g-1"}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	} else if len(outcomes) != 1 || outcomes[0].Error != "" {
		t.Fatalf("outcomes = %+v, want a clean apply", outcomes)
	}

	// The re-apply loop, on the plugin's own identity.
	loop := reconcile.Loop{Hub: hub, Store: store, Every: time.Hour}
	if err := loop.Once(ctx); err != nil {
		t.Fatalf("reconcile Once: %v", err)
	}

	// The remove, which takes both rows back.
	if _, err := setup.Remove(ctx, hub, store, nil, "tok", "a-1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 {
		t.Fatal("the lifecycle made no hub calls at all")
	}

	var assignments, unassignments []string
	for _, c := range calls {
		if strings.Contains(c.path, "enabledSkills") || strings.Contains(c.body, "enabledSkills") {
			t.Errorf("%s %s body %q names enabledSkills, which the hub at/after 530070a ignores", c.method, c.path, c.body)
		}
		if strings.Contains(c.path, "/assignments/") {
			switch c.method {
			case http.MethodPut:
				assignments = append(assignments, c.path)
			case http.MethodDelete:
				unassignments = append(unassignments, c.path)
			default:
				t.Errorf("%s %s: an assignment route is only PUT or DELETE", c.method, c.path)
			}
			if c.body != "" {
				t.Errorf("%s %s sent body %q, want no body", c.method, c.path, c.body)
			}
		}
		if c.method == http.MethodPut && strings.HasPrefix(c.path, "/api/v1/agent-images/") && !strings.HasSuffix(c.path, "/refresh-mcp") {
			if strings.Contains(c.body, "skill") {
				t.Errorf("image update %s carried body %q, want the MCP list and nothing skill-shaped", c.path, c.body)
			}
		}
	}

	// The grant went to the agent's resource id, under the skill's own id — the two
	// route keys the hub's own spelling makes easy to confuse. Two grants are expected:
	// the wizard's, and the loop's, which reads the same skill-less agent again because
	// this stub hub does not remember writes — proof the loop really took its pass.
	if len(assignments) < 2 {
		t.Errorf("assignments = %v, want one grant from the apply and one from the loop", assignments)
	}
	if !slices.Contains(assignments, "/api/v1/skills/"+setup.SkillName+"/assignments/a-1") {
		t.Errorf("assignments = %v, want the skill granted to agent id a-1", assignments)
	}
	for _, p := range assignments {
		if strings.Contains(p, "Alpha") {
			t.Errorf("assignment %s addresses the agent by display name", p)
		}
	}
	if !slices.Contains(unassignments, "/api/v1/skills/"+setup.SkillName+"/assignments/a-1") {
		t.Errorf("unassignments = %v, want the grant taken back from agent id a-1", unassignments)
	}
}
