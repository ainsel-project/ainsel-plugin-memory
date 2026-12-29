package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/transcript"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// The two answers `source` takes. They are the console's vocabulary for where an entry
// came from, and the invocation panel's label depends on telling them apart.
const (
	sourcePlugin     = "plugin"
	sourceTranscript = "transcript"
)

// invocationActivity serves one run's memory calls: what memory a single run used.
//
// It answers from the plugin's own log first — the rows the tool calls left behind — and
// falls back to the run's transcript only when the log has nothing, which is the case the
// fallback exists for (review focus 5): a run from before this plugin, made through the
// old mem0 MCP server, wrote no rows here and would otherwise show an empty panel that
// reads like "this run remembered nothing". The `source` field is what tells the console
// which of the two it is looking at, and the panel labels a reconstructed run
// "from transcript".
//
// The transcript is the fallback and not a second opinion: reading both on every run would
// double the hub reads for the runs the plugin watched itself, and the two answers can
// disagree — the log is what the plugin saw, so it wins wherever both exist.
//
// store may be nil — a plugin run with no activity volume — which is answered as "the log
// has nothing", the same path a pre-plugin run takes: the transcript can still answer.
//
// A run the hub does not know is a different case, and the log is asked there too: the
// plugin's rows are the record this view is built from, and they outlive the hub's record of an
// agent that has since been retired. The 404 stands when the log holds nothing this caller may
// read, so "no such run" stays distinguishable from "that run remembered nothing".
func invocationActivity(h hubapi.Hub, store *activity.Store, vis visibility.Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, func(ctx context.Context) (any, error) {
			id := strings.TrimSpace(r.PathValue("id"))
			if id == "" {
				return nil, badRequest("an invocation id is required")
			}
			// Whose run this is cannot be answered without the hub, and the answer decides
			// everything after it — so a plugin run on its own has nothing to show here.
			if h == nil {
				return nil, errNoHub
			}

			credential := hubpkg.CredentialFromContext(ctx)
			agent, err := h.Invocation(ctx, credential, id)
			if err != nil {
				// The hub's refusals mean three different things to the console: a run nobody
				// has is a 404, a run this caller may not read is the empty answer an invisible
				// agent gets on every route, and a hub that would not answer at all is the 502
				// the page shows as a hub problem. The first two are worth telling apart from
				// each other — "no such run" and "nothing to show" are different statements —
				// but not from what a readable empty run answers with.
				var status *hubpkg.StatusError
				if errors.As(err, &status) {
					switch status.Code {
					case http.StatusNotFound:
						// The hub has no record of this run, which is not the same as the run
						// having made no calls: the plugin's own rows are the record this view is
						// built from, and they outlive the hub's record of an agent that has since
						// been retired. Answer from the log before saying there is nothing to see.
						// The transcript is not an option here — the hub reading the run's
						// conversation is asked about a run it just said it does not have.
						kept, err := rowsForCaller(ctx, store, vis, id)
						if err != nil {
							return nil, err
						}
						if len(kept) > 0 {
							return activityBody{Source: sourcePlugin, Entries: kept}, nil
						}
						return nil, &answerError{status: http.StatusNotFound, message: "no such invocation"}
					case http.StatusForbidden:
						// The hub runs the visibility rule on this read itself — requireRead on the
						// run's agent — so its 403 is the answer the check below would have given,
						// arriving first. Passing it through would answer with a status no readable
						// run produces, and the gap between 403 and 404 is exactly "this run exists
						// and is somebody else's". Neither the log nor the transcript is opened
						// from here, so nothing either holds can be read out of the reply.
						return noAccessBody(), nil
					}
				}
				return nil, err
			}

			// The rows of a run belong to an agent, and the caller may not be allowed to
			// read that agent — so visibility is settled before either the log or the
			// transcript is opened, and nothing either of them holds can be inferred from
			// the shape of the reply.
			readable, err := readableAgents(ctx, vis, []string{agent})
			if err != nil {
				return nil, err
			}
			if !readable[agent] {
				return noAccessBody(), nil
			}

			kept, err := rowsForCaller(ctx, store, vis, id, agent)
			if err != nil {
				return nil, err
			}
			if len(kept) > 0 {
				return activityBody{Source: sourcePlugin, Entries: kept}, nil
			}

			body, err := h.Conversation(ctx, credential, id)
			if err != nil {
				return nil, err
			}
			return activityBody{
				Source:  sourceTranscript,
				Entries: activityViews(transcript.MemoryCalls(body, nil)),
			}, nil
		})
	}
}

// rowsForCaller reads this run's rows out of the plugin's own log and keeps the ones the
// caller may read, in the order the calls happened. `known` names an agent the caller above
// has already been granted, so the common case — a run whose rows belong to the agent the run
// itself belongs to — asks the hub nothing more.
//
// It asks when the rows name somebody else, because a run's rows belong to whichever agents
// made the calls: a chat invocation that called another agent's tools leaves that agent's rows
// behind under the same id, and a caller allowed the run is not thereby allowed that agent.
// A row with no agent on it is nobody's to grant, and is not shown.
//
// No rows is not an error — it is what tells the caller above to look at the transcript, or to
// keep the 404.
func rowsForCaller(ctx context.Context, store *activity.Store, vis visibility.Checker, id string, known ...string) ([]activityView, error) {
	if store == nil {
		return nil, nil
	}
	rows, err := store.ByInvocation(ctx, id)
	if err != nil {
		// The plugin's own store: not the hub's fault and not the caller's.
		log.Printf("api: %v", err)
		return nil, &answerError{status: http.StatusInternalServerError, message: "activity log unavailable"}
	}
	if len(rows) == 0 {
		return nil, nil
	}

	readable := map[string]bool{}
	for _, a := range known {
		readable[a] = true
	}
	var unchecked []string
	for _, e := range rows {
		if e.Agent == "" || readable[e.Agent] || slices.Contains(unchecked, e.Agent) {
			continue
		}
		unchecked = append(unchecked, e.Agent)
	}
	if len(unchecked) > 0 {
		checked, err := readableAgents(ctx, vis, unchecked)
		if err != nil {
			return nil, err
		}
		for a := range checked {
			readable[a] = true
		}
	}

	views := activityViews(rows)
	out := views[:0]
	for i, e := range rows {
		if readable[e.Agent] {
			out = append(out, views[i])
		}
	}
	return out, nil
}

// -- the answer, as the console reads it ------------------------------------------------

// noAccessBody is the answer for a run whose agent the caller may not read, wherever that is
// settled — by the hub's 403 on the run, or by the visibility check below. Review focus 3:
// it is the same body a readable run with nothing to show gets, down to the source. An answer
// that named a source the caller's own readable runs never produce would say that this run
// exists and is someone else's, which is more than a caller who cannot see it is told.
func noAccessBody() activityBody {
	return activityBody{Source: sourceTranscript, Entries: []activityView{}}
}

// activityBody is one run's memory calls, and where they were read from.
type activityBody struct {
	Source  string         `json:"source"`
	Entries []activityView `json:"entries"`
}

// activityView is one call, from either source. ID is the activity row's id and is 0 for a
// call reconstructed from the transcript, which has no row behind it. Error is empty for a
// call that worked, and a failed call carries what the tool answered with — the row is
// evidence of the attempt either way.
type activityView struct {
	ID           int64     `json:"id"`
	Agent        string    `json:"agent"`
	InvocationID string    `json:"invocationId"`
	Tool         string    `json:"tool"`
	Text         string    `json:"text"`
	ResultCount  int       `json:"resultCount"`
	OK           bool      `json:"ok"`
	Error        string    `json:"error"`
	At           time.Time `json:"at"`
}

// activityViews renders rows for the console, in the order they were handed over: the log's
// ByInvocation already returns a run's rows in the order the calls happened, and the
// transcript reader returns them in the order its rows were written.
func activityViews(rows []activity.Entry) []activityView {
	out := make([]activityView, 0, len(rows))
	for _, e := range rows {
		out = append(out, activityView{
			ID:           e.ID,
			Agent:        e.Agent,
			InvocationID: e.InvocationID,
			Tool:         e.Tool,
			Text:         e.Text,
			ResultCount:  e.ResultCount,
			OK:           e.OK,
			Error:        e.Error,
			At:           e.At,
		})
	}
	return out
}
