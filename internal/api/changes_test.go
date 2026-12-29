package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

type changesAnswer struct {
	Changes []struct {
		ID           int64     `json:"id"`
		Dreamer      string    `json:"dreamer"`
		Target       string    `json:"target"`
		InvocationID string    `json:"invocationId"`
		Tool         string    `json:"tool"`
		MemoryID     string    `json:"memoryId"`
		Before       string    `json:"before"`
		After        string    `json:"after"`
		Reason       string    `json:"reason"`
		At           time.Time `json:"at"`
	} `json:"changes"`
}

func seedChanges(t *testing.T, log *activity.Store, cs ...activity.Change) {
	t.Helper()
	if err := log.RecordChanges(context.Background(), cs); err != nil {
		t.Fatalf("seed changes: %v", err)
	}
}

func TestInvocationChangesListsTheRunsChanges(t *testing.T) {
	log := openLog(t)
	now := time.Now()
	seedChanges(t, log,
		activity.Change{Dreamer: "a-dreamer", Target: "a-refiner", InvocationID: "inv-1", Tool: "merge_memories", MemoryID: "m1", Before: "old one", After: "merged", Reason: "dupes", At: now.Add(-time.Minute)},
		activity.Change{Dreamer: "a-dreamer", Target: "a-refiner", InvocationID: "inv-1", Tool: "delete_memories", MemoryID: "m2", Before: "wrong", Reason: "incorrect", At: now},
		activity.Change{Dreamer: "a-dreamer", Target: "a-refiner", InvocationID: "inv-other", Tool: "update_memory", MemoryID: "m3", Before: "x", After: "y", Reason: "r", At: now},
	)
	h := newAPI(t, &hubapi.Fake{}, nil, log, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/invocations/inv-1/changes")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (body %q)", rec.Code, rec.Body.String())
	}
	var answer changesAnswer
	decode(t, rec, &answer)
	if len(answer.Changes) != 2 {
		t.Fatalf("changes are %+v, want this run's two", answer.Changes)
	}
	first := answer.Changes[0]
	if first.Tool != "merge_memories" || first.Before != "old one" || first.After != "merged" || first.Reason != "dupes" || first.Target != "a-refiner" || first.MemoryID != "m1" {
		t.Errorf("first change is %+v", first)
	}
}

func TestInvocationChangesRespectVisibility(t *testing.T) {
	log := openLog(t)
	seedChanges(t, log,
		activity.Change{Dreamer: "a-dreamer", Target: "a-hidden", InvocationID: "inv-1", Tool: "update_memory", MemoryID: "m1", Before: "secret", After: "s", Reason: "r", At: time.Unix(1700000000, 0)},
		activity.Change{Dreamer: "a-dreamer", Target: "a-visible", InvocationID: "inv-1", Tool: "update_memory", MemoryID: "m2", Before: "ok", After: "o", Reason: "r", At: time.Unix(1700000001, 0)},
	)
	h := newAPI(t, &hubapi.Fake{}, nil, log, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/invocations/inv-1/changes")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d (body %q)", rec.Code, rec.Body.String())
	}
	var answer changesAnswer
	decode(t, rec, &answer)
	if len(answer.Changes) != 1 || answer.Changes[0].Target != "a-visible" {
		t.Errorf("changes are %+v, want only the readable target's", answer.Changes)
	}

	// Nothing readable at all is the empty list, never null and never an error.
	h = newAPI(t, &hubapi.Fake{}, nil, log, visibility.AllowList{Agents: []string{"a-none"}})
	rec = get(t, h, "/api/invocations/inv-1/changes")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"changes":[]`) {
		t.Errorf("answer is %d %q, want 200 with an empty list", rec.Code, rec.Body.String())
	}
}

func TestInvocationChangesWithoutACredentialIsRefused(t *testing.T) {
	h := newAPI(t, &hubapi.Fake{}, nil, openLog(t), visibility.AllowList{Agents: []string{"a-refiner"}})
	rec := getAs(t, h, "/api/invocations/inv-1/changes", "", callerContext)
	wantError(t, rec, http.StatusUnauthorized, "missing credential")
}
