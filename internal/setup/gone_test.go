package setup_test

import (
	"context"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

func goneHub() *setup.FakeHub {
	return &setup.FakeHub{
		Groups:   []string{"g-1"},
		Agents:   []setup.AgentState{{ID: "a-1", GroupID: "g-1"}},
		Triggers: map[string]bool{"cron-1": true},
	}
}

func TestAgentGoneAnswers(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		setup    func(*setup.FakeHub)
		id       string
		group    string
		wantGone bool
		wantErr  bool
	}{
		{"present", func(*setup.FakeHub) {}, "a-1", "g-1", false, false},
		{"404 is gone", func(*setup.FakeHub) {}, "never-was", "g-1", true, false},
		{"console-deleted: 403 and absent from a complete listing", func(h *setup.FakeHub) { h.ConsoleDeleteAgent("a-1") }, "a-1", "g-1", true, false},
		{"403 but still listed", func(h *setup.FakeHub) { h.AgentExistsErr = setup.ForbiddenErr() }, "a-1", "g-1", false, true},
		{"403 and absent, but the listing is incomplete", func(h *setup.FakeHub) {
			h.ConsoleDeleteAgent("a-1")
			h.AgentListIncomplete = true
		}, "a-1", "g-1", false, true},
		{"403 and absent, but the group is not the plugin's", func(h *setup.FakeHub) {
			h.ConsoleDeleteAgent("a-1")
			h.Groups = []string{"other"}
		}, "a-1", "g-1", false, true},
		{"server error", func(h *setup.FakeHub) { h.AgentExistsErr = setup.ServerErr() }, "a-1", "g-1", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hub := goneHub()
			c.setup(hub)
			gone, err := setup.AgentGone(ctx, hub, "bg", c.id, c.group)
			if gone != c.wantGone || (err != nil) != c.wantErr {
				t.Fatalf("gone=%v err=%v, want gone=%v err=%v", gone, err, c.wantGone, c.wantErr)
			}
		})
	}
}

func TestTriggerGoneAnswers(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		setup    func(*setup.FakeHub)
		id       string
		wantGone bool
		wantErr  bool
	}{
		{"present", func(*setup.FakeHub) {}, "cron-1", false, false},
		{"404 is gone", func(*setup.FakeHub) {}, "never-was", true, false},
		{"console-deleted", func(h *setup.FakeHub) { h.ConsoleDeleteTrigger("cron-1") }, "cron-1", true, false},
		{"403 but still listed", func(h *setup.FakeHub) { h.TriggerExistsErr = setup.ForbiddenErr() }, "cron-1", false, true},
		{"403, listing incomplete", func(h *setup.FakeHub) {
			h.ConsoleDeleteTrigger("cron-1")
			h.TriggerListIncomplete = true
		}, "cron-1", false, true},
		{"403, listing refused", func(h *setup.FakeHub) {
			h.ConsoleDeleteTrigger("cron-1")
			h.TriggerListErr = setup.ForbiddenErr()
		}, "cron-1", false, true},
		{"403, group not the plugin's", func(h *setup.FakeHub) {
			h.ConsoleDeleteTrigger("cron-1")
			h.Groups = nil
		}, "cron-1", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hub := goneHub()
			c.setup(hub)
			gone, err := setup.TriggerGone(ctx, hub, "bg", c.id, "g-1")
			if gone != c.wantGone || (err != nil) != c.wantErr {
				t.Fatalf("gone=%v err=%v, want gone=%v err=%v", gone, err, c.wantGone, c.wantErr)
			}
		})
	}
}
