package api

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// personaSummary serves the persona panel: one summary row per agent that uses the persona,
// so an operator looking at a persona sees which of its agents actually reach their memories.
//
// AInsel has no persona→agents route, so hubapi.AgentsForPersona answers from the agent list
// filtered on each agent's persona.id — the contract-free equivalent, documented there. One
// consequence travels with it: this route cannot tell a persona with no agents from a persona
// that does not exist, and answers both as the empty list rather than as a 404 that would
// claim to know which.
func personaSummary(h hubapi.Hub, store *activity.Store, vis visibility.Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, func(ctx context.Context) (any, error) {
			personaID := strings.TrimSpace(r.PathValue("id"))
			if personaID == "" {
				return nil, badRequest("a persona is required")
			}
			since, err := parseSince(r)
			if err != nil {
				return nil, err
			}
			// Which agents use a persona is the hub's fact, not this plugin's.
			if h == nil {
				return nil, errNoHub
			}
			if store == nil {
				return nil, &answerError{
					status: http.StatusServiceUnavailable, message: "activity log unavailable",
				}
			}

			agents, err := h.AgentsForPersona(ctx, hubpkg.CredentialFromContext(ctx), personaID)
			if err != nil {
				return nil, err
			}
			ids := agentIDs(agents)
			readable, err := readableAgents(ctx, vis, ids)
			if err != nil {
				return nil, err
			}
			// Dropped from the answer and not from the question: the checker was asked about
			// every user of the persona, and an unreadable one is simply not named here.
			sums, err := store.Summaries(ctx, visibleInOrder(ids, readable), since)
			if err != nil {
				log.Printf("api: %v", err)
				return nil, &answerError{
					status: http.StatusInternalServerError, message: "activity log unavailable",
				}
			}
			return personaSummaryBody{
				Persona: personaID,
				Agents:  summariesToViews(sums, namesByID(agents)),
			}, nil
		})
	}
}

// -- the answers, as the console reads them ---------------------------------------------

// personaSummaryBody is the persona panel. The persona comes back with its agents so a panel
// can say whose it is even when the list is empty.
type personaSummaryBody struct {
	Persona string        `json:"persona"`
	Agents  []summaryView `json:"agents"`
}

// summaryViewOf is an activity summary as the console reads it.
func summaryViewOf(s activity.AgentSummary) summaryView {
	return summaryView{
		Agent:    s.Agent,
		Searches: s.Searches,
		Stores:   s.Stores,
		Lists:    s.Lists,
		LastUsed: s.LastUsed,
	}
}
