package api

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// invocationChanges serves what one dream run changed: the plugin's own change log, keyed
// by the run's invocation id. The rows belong to the agent the dreamer edited (the target),
// so each is shown only if the caller may read that agent — the same rule as the run's
// activity rows. Unlike the activity route this never asks the hub about the run: the
// change rows carry their target, and a run with no readable rows is the empty list.
func invocationChanges(store *activity.Store, vis visibility.Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, func(ctx context.Context) (any, error) {
			id := strings.TrimSpace(r.PathValue("id"))
			if id == "" {
				return nil, badRequest("an invocation id is required")
			}
			out := changesBody{Changes: []changeView{}}
			if store == nil {
				return out, nil
			}
			rows, err := store.ChangesByInvocation(ctx, id)
			if err != nil {
				log.Printf("api: %v", err)
				return nil, &answerError{status: http.StatusInternalServerError, message: "activity log unavailable"}
			}
			if len(rows) == 0 {
				return out, nil
			}

			var targets []string
			seen := map[string]bool{}
			for _, c := range rows {
				if c.Target != "" && !seen[c.Target] {
					seen[c.Target] = true
					targets = append(targets, c.Target)
				}
			}
			readable, err := readableAgents(ctx, vis, targets)
			if err != nil {
				return nil, err
			}
			for _, c := range rows {
				if readable[c.Target] {
					out.Changes = append(out.Changes, changeView{
						ID: c.ID, Dreamer: c.Dreamer, Target: c.Target, InvocationID: c.InvocationID,
						Tool: c.Tool, MemoryID: c.MemoryID, Before: c.Before, After: c.After,
						Reason: c.Reason, At: c.At,
					})
				}
			}
			return out, nil
		})
	}
}

type changesBody struct {
	Changes []changeView `json:"changes"`
}

// changeView is one dream change as the console reads it. After is empty for an absorbed
// or forgotten memory.
type changeView struct {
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
}
