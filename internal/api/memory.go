// Package api is the plugin's backend API: the read-only views the console's pages
// are built on.
//
// They are plain handlers on their own paths, mounted by internal/server under the
// manifest's api.basePath; the console reaches them through the hub proxy at
// /api/v1/plugins/memory/api/<rest>, which is what puts a caller and a credential on
// the request. Nothing calls /api/… bare.
//
// Every route is a read made as the caller who asked. The plugin's own identity sees
// every agent's memories, so it is never the one that answers: the credential that
// arrived on the request goes to the hub reads, and visibility.Checker decides which
// agents this caller may see before a single memory is fetched. An agent the caller
// was not granted answers as an empty list rather than an error — an error would say
// that there is something here, and that is more than a caller who cannot see it
// should be told.
//
// The bodies are the console's contract rather than the internal types as Go declares
// them: a mem0 user_id goes out as the agent it belongs to, a relevance only a search
// has goes out as null, and a list that is empty goes out as an empty list rather
// than a missing one.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// The page sizes the console's views read at. They are the plugin's own promises: a
// page of memories the size the tools' list page is, capped where the tools cap one,
// so the console never gets an answer bigger than a tool would have produced for the
// same question.
const (
	defaultMemoryLimit = 20
	maxMemoryLimit     = 100
)

// NewMemory serves the console's memory views.
//
// h is the hub read — which agents there are, whose run an invocation was — and may be
// nil for a plugin run on its own, which is answered as "hub not configured" rather
// than a panic. mem is the mem0 server, and may be nil the same way. store is the
// activity log the tool calls leave their rows in, and vis is the answer to which
// agents a caller may read — a missing checker refuses rather than guessing yes.
func NewMemory(h hubapi.Hub, mem *mem0.Client, store *activity.Store, vis visibility.Checker) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/memories", func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, func(ctx context.Context) (any, error) {
			query := r.URL.Query()
			agent := strings.TrimSpace(query.Get("agent"))
			if agent == "" {
				// No scope, no question: mem0 files memories under a user_id,
				// and guessing one would be answering about an agent nobody
				// named.
				return nil, badRequest("an agent is required")
			}
			limit, err := parseLimit(query.Get("limit"))
			if err != nil {
				return nil, err
			}
			q := strings.TrimSpace(query.Get("q"))

			readable, err := readableAgents(ctx, vis, []string{agent})
			if err != nil {
				return nil, err
			}
			if !readable[agent] {
				// Review focus 3: the same empty answer an agent with nothing
				// stored gets — and mem0 is never asked about it.
				return memoriesBody{Agent: agent, Memories: []memoryView{}}, nil
			}

			// Visibility is not existence. The hub's plugin-context route answers
			// "may this caller read this name" from the grant alone, so a deleted
			// agent whose grant lingers is still readable — and asking mem0 about it
			// is the dead end this page exists to avoid: a search over a name nobody
			// can name anymore. The hub's own list is what says which names are still
			// agents, so an absent id is answered as the unknown agent it is, without
			// the read. A plugin run on its own has no list to be absent from, and
			// answers from visibility alone.
			if h != nil {
				onHub, err := h.ListAgents(ctx, hubpkg.CredentialFromContext(ctx))
				if err != nil {
					return nil, err
				}
				if !hubListsAgent(onHub, agent) {
					return memoriesBody{Agent: agent, Memories: []memoryView{}}, nil
				}
			}

			if mem == nil {
				// A standalone run without MEM0_URL: the truth is that nothing
				// is configured, which is not the same story as a mem0 that is
				// down — and neither is an empty list.
				return nil, &answerError{
					status: http.StatusServiceUnavailable, message: "mem0 is not configured",
				}
			}
			var (
				found []mem0.Memory
				mErr  error
			)
			if q != "" {
				found, mErr = mem.Search(ctx, agent, q, limit)
			} else {
				found, mErr = mem.List(ctx, agent, limit)
			}
			if mErr != nil {
				// Review focus 1: the view says what is missing in words the page
				// can show, rather than rendering an empty list that reads like an
				// agent that remembers nothing. Whether mem0 refused or never
				// answered is the log's business; the console's is that the
				// memories are not there to read.
				return nil, &answerError{
					status: http.StatusBadGateway, message: "mem0 unreachable",
				}
			}
			views := memoriesToViews(found)
			mergeRecallStats(ctx, store, agent, views)
			return memoriesBody{Agent: agent, Memories: views, RecallTrackingSince: recallTrackingSince(ctx, store)}, nil
		})
	})

	mux.HandleFunc("GET /api/invocations/{id}/activity", invocationActivity(h, store, vis))
	mux.HandleFunc("GET /api/invocations/{id}/changes", invocationChanges(store, vis))
	mux.HandleFunc("GET /api/personas/{id}/summary", personaSummary(h, store, vis))

	mux.HandleFunc("GET /api/summaries", func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, func(ctx context.Context) (any, error) {
			since, err := parseSince(r)
			if err != nil {
				return nil, err
			}
			// Every readable agent is named, including the ones that have never
			// touched memory — which only the hub's list knows, so a plugin run
			// on its own has no overview to give.
			if h == nil {
				return nil, errNoHub
			}
			if store == nil {
				return nil, &answerError{
					status: http.StatusServiceUnavailable, message: "activity log unavailable",
				}
			}

			agents, err := h.ListAgents(ctx, hubpkg.CredentialFromContext(ctx))
			if err != nil {
				return nil, err
			}
			ids := agentIDs(agents)
			readable, err := readableAgents(ctx, vis, ids)
			if err != nil {
				return nil, err
			}
			// The hub's order kept, the unreadable agents cut from it: they are
			// dropped from the answer, not from the question the checker was asked.
			visible := visibleInOrder(ids, readable)

			sums, err := store.Summaries(ctx, visible, since)
			if err != nil {
				// The plugin's own store: neither the hub's answer nor the
				// caller's fault. The text names the query, never a credential.
				log.Printf("api: %v", err)
				return nil, &answerError{
					status: http.StatusInternalServerError, message: "activity log unavailable",
				}
			}
			if mem == nil {
				return nil, &answerError{
					status: http.StatusServiceUnavailable, message: "mem0 is not configured",
				}
			}
			counts, err := mem.MemoryCounts(ctx)
			if err != nil {
				log.Printf("api: mem0 entity counts unavailable: %v", err)
				return nil, &answerError{
					status: http.StatusBadGateway, message: "mem0 unreachable",
				}
			}
			return summariesBody{
				Since:  sinceOrZero(since),
				Agents: memorySummariesToViews(summariesToViews(sums, namesByID(agents)), counts),
			}, nil
		})
	})

	return mux
}

// -- the routes' answers ---------------------------------------------------------------

// memoriesBody is one agent's memories as the console maps over them. The agent
// comes back with them so a page that asked about one can say whose it is showing
// even when the list is empty.
type memoriesBody struct {
	Agent    string       `json:"agent"`
	Memories []memoryView `json:"memories"`

	// RecallTrackingSince is when recalls started being recorded, null when there is no
	// store to say. A memory older than this with zero recalls may well have been recalled
	// before anything counted, so the page needs the instant to word "never" honestly.
	RecallTrackingSince *time.Time `json:"recallTrackingSince"`
}

// memoryView is one stored memory. UserID arrives as agent — mem0's field name is
// mem0's, and everything this plugin files is filed under an agent id (ruling M1).
// Score is a pointer because only a search result has one: a listed memory has no
// relevance, which is not the same as a relevance of zero.
type memoryView struct {
	ID        string     `json:"id"`
	Agent     string     `json:"agent"`
	Memory    string     `json:"memory"`
	Score     *float64   `json:"score"`
	CreatedAt *time.Time `json:"createdAt"`
	UpdatedAt *time.Time `json:"updatedAt"`

	// Recalls is how often this agent's own search handed the memory back, and
	// LastRecalledAt is when it last did. A memory never recalled is 0 and null —
	// "never", which the page must be able to tell apart from "not counted".
	Recalls        int        `json:"recalls"`
	LastRecalledAt *time.Time `json:"lastRecalledAt"`
}

func memoriesToViews(ms []mem0.Memory) []memoryView {
	out := make([]memoryView, 0, len(ms))
	for _, m := range ms {
		out = append(out, memoryView{
			ID:        m.ID,
			Agent:     m.UserID,
			Memory:    m.Memory,
			Score:     m.Score,
			CreatedAt: m.CreatedAt,
			UpdatedAt: m.UpdatedAt,
		})
	}
	return out
}

// recallTrackingSince reads the tracking start for the body. Like the counts, it is an
// extra the page can do without: no store or a failed read answers nil, and is logged.
func recallTrackingSince(ctx context.Context, store *activity.Store) *time.Time {
	if store == nil {
		return nil
	}
	t, err := store.RecallTrackingSince(ctx)
	if err != nil {
		log.Printf("api: recall tracking start unavailable: %v", err)
		return nil
	}
	return &t
}

// mergeRecallStats fills each view's recall count from the activity log, in one query
// for the whole page. A missing store or a failed read leaves the zeros the views were
// born with: the memories are what the page is for, and a counter that cannot be read
// must not take them down with it. The failure is logged, not answered.
func mergeRecallStats(ctx context.Context, store *activity.Store, agent string, views []memoryView) {
	if store == nil || len(views) == 0 {
		return
	}
	ids := make([]string, 0, len(views))
	for _, v := range views {
		ids = append(ids, v.ID)
	}
	stats, err := store.RecallStats(ctx, agent, ids)
	if err != nil {
		log.Printf("api: recall stats unavailable, answering with zeros: %v", err)
		return
	}
	for i := range views {
		if st, ok := stats[views[i].ID]; ok {
			views[i].Recalls = st.Count
			views[i].LastRecalledAt = st.Last
		}
	}
}

// summariesBody is the overview: every agent the caller may read, with activity
// counts and mem0's stored-memory counts. Since echoes the activity window and is
// null for an unbounded one, so a page can show what it actually asked about.
type summariesBody struct {
	Since  *time.Time          `json:"since"`
	Agents []memorySummaryView `json:"agents"`
}

// memorySummaryView adds the stored-memory count to the activity summary. The
// count comes from mem0's aggregate /entities route, not from the activity log.
type memorySummaryView struct {
	summaryView
	Memories int `json:"memories"`
}

// summaryView is one agent's counts. An agent with no rows is a row of zeros and a
// null lastUsed — "never", which the console must be able to tell apart from a call
// it did not count.
type summaryView struct {
	Agent string `json:"agent"`
	// Name is the hub's display name for Agent — a label only. Agent stays the identity
	// (the mem0 user_id, the visibility key, the option value). Empty when the hub gave
	// none; the console then shows the id.
	Name     string     `json:"name"`
	Searches int        `json:"searches"`
	Stores   int        `json:"stores"`
	Lists    int        `json:"lists"`
	LastUsed *time.Time `json:"lastUsed"`
}

// summariesToViews labels each summary with its agent's display name from names (id →
// name), which the handler builds from the hub agents it already holds. The activity
// log keeps ids only: a name is a hub fact, looked up here and never stored.
func summariesToViews(sums []activity.AgentSummary, names map[string]string) []summaryView {
	out := make([]summaryView, 0, len(sums))
	for _, s := range sums {
		v := summaryViewOf(s)
		v.Name = names[s.Agent]
		out = append(out, v)
	}
	return out
}

// memorySummariesToViews attaches mem0's per-agent counts to the activity
// summaries. Agents absent from the entity response have zero memories.
func memorySummariesToViews(views []summaryView, counts map[string]int) []memorySummaryView {
	out := make([]memorySummaryView, 0, len(views))
	for _, view := range views {
		out = append(out, memorySummaryView{
			summaryView: view,
			Memories:    counts[view.Agent],
		})
	}
	return out
}

// namesByID is the id → display name lookup of an agent list.
func namesByID(agents []hubapi.Agent) map[string]string {
	names := make(map[string]string, len(agents))
	for _, a := range agents {
		if a.Name != "" {
			names[a.ID] = a.Name
		}
	}
	return names
}

// agentIDs is the list of ids an agent list holds, in the hub's order: what the overview asks
// the visibility check and the activity log about. The overview counts by id alone; the
// display names only label the answer (namesByID).
func agentIDs(agents []hubapi.Agent) []string {
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	return ids
}

// hubListsAgent reports whether the hub's list carries this id — the question the
// memories route asks of a readable agent before it asks mem0 anything. It scans
// the list directly: this answers one membership question, so it should not
// allocate the full id slice to answer it.
func hubListsAgent(agents []hubapi.Agent, id string) bool {
	for _, a := range agents {
		if a.ID == id {
			return true
		}
	}
	return false
}

// visibleInOrder keeps the candidates in the order they were asked about, with the ones this
// caller may not read cut. Order matters to the answers: the overview and the persona panel
// list agents in the hub's order, and a set would have made that up.
func visibleInOrder(candidates []string, readable map[string]bool) []string {
	visible := make([]string, 0, len(candidates))
	for _, name := range candidates {
		if readable[name] {
			visible = append(visible, name)
		}
	}
	return visible
}

// -- the answers every route gives the same way ----------------------------------------

// serve runs one read as the caller the request arrived with, and answers with what it
// returns.
func serve(w http.ResponseWriter, r *http.Request, read func(context.Context) (any, error)) {
	ctx, ok := stageCaller(w, r)
	if !ok {
		return
	}
	out, err := read(ctx)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// stageCaller puts the caller and the credential the hub forwarded on the request's
// context, so every hub and visibility call the read makes is made as the caller who
// asked, and the hub answers with exactly what they may see (ruling C5).
//
// A request that arrived with no credential is refused rather than answered from the
// plugin's own identity — the backend rule, and the standalone case: the plugin's
// identity sees every agent, which is the wrong answer to give whoever is behind the
// request. A missing X-Ainsel-Context is not refused here: it is normal on a request
// the hub did not make on a user's behalf, and the visibility check is what needs a
// caller and refuses without one.
func stageCaller(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	credential := hubpkg.CredentialFromRequest(r)
	if credential == "" {
		writeError(w, http.StatusUnauthorized, "missing credential")
		return nil, false
	}
	ctx := hubpkg.WithCredential(r.Context(), credential)
	if caller, ok := hubpkg.CallerFromRequest(r); ok {
		ctx = hubpkg.WithCaller(ctx, caller)
	}
	return ctx, true
}

// readableAgents asks the visibility checker which of the candidates the caller on the
// context may read, and answers as a set: "may I read this one" is how the routes
// read it. The caller is the one the hub put in X-Ainsel-Context; an absent one rides
// along as the zero Caller, which the checker refuses — nobody resolved is nobody to
// grant.
//
// A missing checker is a refusal, not a permissive default: nothing here may answer
// "yes" to that question on its own.
func readableAgents(ctx context.Context, vis visibility.Checker, candidates []string) (map[string]bool, error) {
	if vis == nil {
		return nil, &answerError{
			status: http.StatusServiceUnavailable, message: "visibility unavailable",
		}
	}
	if len(candidates) == 0 {
		return map[string]bool{}, nil
	}

	caller, _ := hubpkg.CallerFromContext(ctx)
	visible, err := vis.ReadableAgents(ctx, caller, candidates)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(visible))
	for _, name := range visible {
		set[name] = true
	}
	return set, nil
}

// answerError is a request's answer that is a status rather than a body: what went
// wrong, and the one line to say it with. A read returns one instead of writing it, so
// the gate in serve and the mapping from error to reply stay in one place.
type answerError struct {
	status  int
	message string
}

func (e *answerError) Error() string { return "api: " + e.message }

func badRequest(message string) error {
	return &answerError{status: http.StatusBadRequest, message: message}
}

// errNoHub is the state of a plugin run on its own, which is answered rather than
// logged: it is not a failure, it is what there is.
var errNoHub = &answerError{
	status: http.StatusServiceUnavailable, message: "hub not configured",
}

// writeFailure turns what a read came back with into an answer.
func writeFailure(w http.ResponseWriter, err error) {
	var answer *answerError
	if errors.As(err, &answer) {
		writeError(w, answer.status, answer.message)
		return
	}

	// Anything else came from the hub — a hubapi read, or the visibility lookup. Two of its
	// answers are the caller's own and are handed back as what they are: a 401 is the hub
	// working and saying the credential this request carried is no longer one it accepts — a
	// hub to be waiting for is the wrong thing to tell the console about when the hub is
	// answering fine and the caller is the one out of key — and a 403 is the hub working and
	// saying this caller may not see it. Everything else is a hub the plugin got no usable
	// reply out of. The status is the whole of what is logged: a hub error's text names the
	// path, and nothing here is worth the risk of echoing a header into a log.
	var status *hubpkg.StatusError
	if errors.As(err, &status) {
		switch status.Code {
		case http.StatusUnauthorized:
			log.Printf("api: the hub no longer accepts the credential this request carried (%d)", status.Code)
			writeError(w, http.StatusUnauthorized, "credential expired")
			return
		case http.StatusForbidden:
			log.Printf("api: hub refused the caller (%d)", status.Code)
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		log.Printf("api: hub returned %d", status.Code)
		writeError(w, http.StatusBadGateway, "hub unavailable")
		return
	}
	log.Printf("api: hub did not answer: %v", err)
	writeError(w, http.StatusBadGateway, "hub unavailable")
}

// writeJSON answers with a body.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status line is already out, so an encode failure leaves the client with a
	// short body; the usual cause is the client having gone.
	_ = json.NewEncoder(w).Encode(body)
}

// writeError answers with the one field a failure has.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{Error: message})
}

// -- the parameters the routes read ------------------------------------------------------

// parseLimit reads the `limit` parameter: a page size, defaulting to the tools' page
// and capped at their ceiling. A value that is not a positive number is refused rather
// than read as the default: a page that asked for five and was handed twenty has been
// shown something it did not ask for.
func parseLimit(raw string) (int, error) {
	if raw == "" {
		return defaultMemoryLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, badRequest("invalid limit")
	}
	if n > maxMemoryLimit {
		return maxMemoryLimit, nil
	}
	return n, nil
}

// parseSince reads the `since` parameter: a window in days ("7d"), a moment in
// RFC3339, or nothing at all, which is the whole history.
//
// A value that is neither is refused rather than read as the default: a console that
// asks for a week and is handed a month has been told something it did not ask.
func parseSince(r *http.Request) (time.Time, error) {
	raw := r.URL.Query().Get("since")
	if raw == "" {
		return time.Time{}, nil
	}
	if d, ok := daysBack(raw); ok {
		return time.Now().Add(-d), nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, badRequest("invalid since")
	}
	return at, nil
}

// daysBack reads the "<N>d" form: a whole number of days back from now. A negative
// count is not a window into the future, and a non-integer is not a window at all.
func daysBack(raw string) (time.Duration, bool) {
	digits, found := strings.CutSuffix(raw, "d")
	if !found {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * 24 * time.Hour, true
}

// sinceOrZero is the window's start as the body carries it: a moment when one was
// asked for, null when the whole history is being counted — "everything", which the
// console must not read as "since the year one".
func sinceOrZero(since time.Time) *time.Time {
	if since.IsZero() {
		return nil
	}
	return &since
}
