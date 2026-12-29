package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/mark3labs/mcp-go/mcp"
)

// The dreamer's five tools. A dreamer is an agent bound to exactly one other agent (its
// target), and these are how it consolidates the target's memories: merge what repeats,
// resolve what conflicts, sharpen what is vague, and — last, rarely, only for what is
// wrong — forget. Every other agent only ever adds memories, so each handler starts by
// asking the binding table who the caller dreams for and refuses a caller with no answer.
//
// As everywhere in this plugin, no argument names an agent. The target is read from the
// binding of the caller's own agent id on every call, so an unbind takes effect on the
// very next call, and the ids a tool is given are checked against the target before
// anything is written.

const (
	toolGetDreamContext   = "get_dream_context"
	toolListDreamMemories = "list_dream_memories"
	toolUpdateMemory      = "update_memory"
	toolMergeMemories     = "merge_memories"
	toolDeleteMemories    = "delete_memories"
)

// The rules a dream is held to, spelled once: the descriptions promise them and the
// handlers enforce them.
const (
	// recallWindow is how long a recall protects a memory from being forgotten: something
	// the agent searched for within a month is in use, whatever the dreamer thinks of it.
	recallWindow     = 30 * 24 * time.Hour
	recallWindowDays = 30

	// forgetWindow is the rolling period the forget cap is counted over.
	forgetWindow = 24 * time.Hour

	// forgetDivisor makes the cap: one twentieth (five percent) of the target's memories may
	// be forgotten per window, and never fewer than one so a small store is not immune to a
	// correction.
	forgetDivisor = 20

	// maxMergeAbsorbed bounds one merge: a merge that folds in more than this is a
	// rewrite of the store, and is better done as several merges each with its own reason.
	maxMergeAbsorbed = 10

	defaultDreamPage = 50
	maxDreamPage     = 200
)

// errNotDreamers is the refusal for a caller with no binding, worded as scope words a
// caller of the wrong kind: from where the caller stands, the tool is simply not theirs.
const errNotDreamers = "tool not available for this caller"

// forgetMu serialises count -> delete -> record in deleteMemories. Each MCP request runs in
// its own goroutine, and a dreamer issuing parallel delete calls would otherwise have every
// one read the same forgotten count and delete up to the whole cap. Process-wide rather than
// per dreamer: forgets are rare and a plugin runs one process over one log.
var forgetMu sync.Mutex

func getDreamContextTool() mcp.Tool {
	return mcp.NewTool(toolGetDreamContext,
		mcp.WithDescription("Read what you need to dream for your target agent: who it is, its persona, how many memories it holds, how far recall tracking reaches back, and how many memories you may still forget today."),
		readOnlyHints(),
	)
}

func listDreamMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolListDreamMemories,
		mcp.WithDescription("List your target's memories, oldest first, each with how often and when it was last recalled. Pages are stable within a dream."),
		mcp.WithInteger("offset", mcp.Description("How many memories to skip. Defaults to 0.")),
		mcp.WithInteger("limit", mcp.Description("How many memories to return, at most 200. Defaults to 50.")),
		readOnlyHints(),
	)
}

func updateMemoryTool() mcp.Tool {
	return mcp.NewTool(toolUpdateMemory,
		mcp.WithDescription("Rewrite one of your target's memories in place to make it sharper or correct it; the old text is kept in the change log with your reason."),
		mcp.WithString("id", mcp.Required(), mcp.Description("The memory's id, from list_dream_memories.")),
		mcp.WithString("text", mcp.Required(), mcp.Description("The memory's new text, a statement worth finding again.")),
		mcp.WithString("reason", mcp.Required(), mcp.Description("Why the memory changes.")),
		dreamWriteHints(false),
	)
}

func mergeMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolMergeMemories,
		mcp.WithDescription("Merge memories that say the same thing: the survivor takes the combined text and every absorbed memory is removed, with all their old texts kept in the change log."),
		mcp.WithString("survivor_id", mcp.Required(), mcp.Description("The memory that stays and is rewritten.")),
		mcp.WithArray("absorbed_ids", mcp.Required(), mcp.Description("The memories folded into the survivor and removed; at least one, none equal to the survivor."), mcp.WithStringItems()),
		mcp.WithString("text", mcp.Required(), mcp.Description("The survivor's combined text, losing nothing the absorbed memories said.")),
		mcp.WithString("reason", mcp.Required(), mcp.Description("Why these memories belong together.")),
		dreamWriteHints(false),
	)
}

func deleteMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolDeleteMemories,
		mcp.WithDescription("Forget memories that are wrong — contradicted or plainly false. Last step of a dream, rarely used; never for memories that are merely unused."),
		mcp.WithArray("ids", mcp.Required(), mcp.Description("The memories to forget; at least one. The whole call is refused if any was recalled in the last 30 days or if it would pass today's forget cap."), mcp.WithStringItems()),
		mcp.WithString("reason", mcp.Required(), mcp.Description("Why each of them is wrong.")),
		dreamWriteHints(true),
	)
}

// dreamWriteHints states the write tools' annotations. Only forgetting is destructive: an
// update or a merge loses nothing, since the before-text of every memory it touches stays
// in the change log. None of them is idempotent — a second identical call is a second change.
func dreamWriteHints(destructive bool) mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(false)(t)
		mcp.WithDestructiveHintAnnotation(destructive)(t)
		mcp.WithIdempotentHintAnnotation(false)(t)
		mcp.WithOpenWorldHintAnnotation(false)(t)
	}
}

// PersonaReader answers what persona an agent uses. The plugin reads its dream target's
// persona with its own background credential, because the dreamer's does not carry
// personas:read; the implementation owns that, so this package never sees a credential.
type PersonaReader interface {
	PersonaOf(ctx context.Context, agentID string) (name, text string, err error)
}

// dreamScope resolves the caller into the dreamer it is and the target it dreams for.
// A caller with no binding — every ordinary agent — is refused and still leaves its row
// under its own id, because an agent probing for tools it was never given is what the
// log is read back for. A refused scope (no caller at all) leaves no row, as in scope.
func (t memoryTools) dreamScope(ctx context.Context, tool string) (s agentScope, target string, refused *mcp.CallToolResult) {
	s, refused = t.scope(ctx)
	if refused != nil {
		return agentScope{}, "", refused
	}
	if t.binds == nil {
		return s, "", t.refuse(ctx, s, tool, "", errNotDreamers)
	}
	target, ok, err := t.binds.TargetOf(ctx, s.agent)
	if err != nil {
		slog.Warn("memory: cannot read dream binding", "agent", s.agent, "error", err)
		return s, "", t.refuse(ctx, s, tool, "", errBindingsReadFail)
	}
	if !ok {
		return s, "", t.refuse(ctx, s, tool, "", errNotDreamers)
	}
	if t.excl != nil {
		excluded, err := t.excl.IsExcluded(ctx, target)
		if err != nil {
			slog.Warn("memory: cannot read memory settings", "target", target, "error", err)
			return s, "", t.refuse(ctx, s, tool, "", errSettingsReadFail)
		}
		if excluded {
			return s, "", t.refuse(ctx, s, tool, "", errTargetExcluded)
		}
	}
	return s, target, nil
}

// -- reads ------------------------------------------------------------------------

// targetMemories reads everything the target holds, oldest first. mem0's own order is
// unspecified, and a page of a dream has to stay put while the dreamer walks the rest.
func (t memoryTools) targetMemories(ctx context.Context, target string) ([]mem0.Memory, error) {
	if t.mem == nil {
		return nil, errMem0NotConfigured
	}
	ms, err := t.mem.List(ctx, target, mem0.MaxListAll)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(ms, func(i, j int) bool {
		a, b := ms[i].CreatedAt, ms[j].CreatedAt
		switch {
		case a == nil && b == nil:
			return ms[i].ID < ms[j].ID
		case a == nil:
			return true
		case b == nil:
			return false
		case a.Equal(*b):
			return ms[i].ID < ms[j].ID
		}
		return a.Before(*b)
	})
	return ms, nil
}

// forgetCap is how many memories may be forgotten per window out of total: five percent,
// rounded down, but at least one.
func forgetCap(total int) int {
	if total <= 0 {
		return 0
	}
	return max(1, total/forgetDivisor)
}

func (t memoryTools) getDreamContext(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, target, refused := t.dreamScope(ctx, toolGetDreamContext)
	if refused != nil {
		return refused, nil
	}
	fail := func(msg string) (*mcp.CallToolResult, error) {
		return t.refuse(ctx, s, toolGetDreamContext, "", msg), nil
	}

	ms, err := t.targetMemories(ctx, target)
	if err != nil {
		return fail(failureText(err))
	}
	if t.log == nil {
		return fail("activity log is not configured")
	}
	since, err := t.log.RecallTrackingSince(ctx)
	if err != nil {
		slog.Warn("memory: cannot read recall tracking start", "error", err)
		return fail("recall tracking unavailable")
	}
	now := time.Now()
	forgotten, err := t.log.ForgottenSince(ctx, target, now.Add(-forgetWindow))
	if err != nil {
		slog.Warn("memory: cannot count forgotten memories", "target", target, "error", err)
		return fail("change log unavailable")
	}

	// No persona reader is a plugin with no hub, and a reader that fails is a hub that is
	// down: in both the dreamer still dreams, with an empty persona it is told about.
	var persona struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	personaUnavailable := t.personas == nil
	if t.personas != nil {
		persona.Name, persona.Text, err = t.personas.PersonaOf(ctx, target)
		if err != nil {
			// The dream can go on without it; personaUnavailable tells the dreamer it is
			// working without knowing what its target is for, so it can be careful.
			slog.Warn("memory: cannot read the dream target's persona", "target", target, "error", err)
			persona.Name, persona.Text, personaUnavailable = "", "", true
		}
	}

	t.record(ctx, s, toolGetDreamContext, "", 1, "")
	return jsonAny(map[string]any{
		"target":              target,
		"persona":             persona,
		"personaUnavailable":  personaUnavailable,
		"memoryCount":         len(ms),
		"recallTrackingSince": since,
		"recallWindowDays":    recallWindowDays,
		"forgetCapToday":      forgetCap(len(ms)),
		"forgottenToday":      forgotten,
		"historyYoung":        now.Sub(since) < recallWindow,
	}), nil
}

func (t memoryTools) listDreamMemories(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, target, refused := t.dreamScope(ctx, toolListDreamMemories)
	if refused != nil {
		return refused, nil
	}
	rawOffset := req.GetFloat("offset", 0)
	page := limit(req, "limit", defaultDreamPage, maxDreamPage)

	ms, err := t.targetMemories(ctx, target)
	if err != nil {
		return t.refuse(ctx, s, toolListDreamMemories, "", failureText(err)), nil
	}
	total := len(ms)
	// Clamp as a float, before any conversion: the offset arrives as a JSON float64, and
	// converting one beyond the int range is implementation-defined (MinInt64 on amd64).
	// Negative and NaN mean the first page; anything at or past the end, an empty one.
	offset := 0
	switch {
	case rawOffset != rawOffset || rawOffset <= 0:
	case rawOffset >= float64(total):
		offset = total
	default:
		offset = int(rawOffset)
	}
	ms = ms[offset:min(offset+page, total)]

	ids := make([]string, 0, len(ms))
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	var stats map[string]activity.RecallStat
	if t.log != nil {
		if stats, err = t.log.RecallStats(ctx, target, ids); err != nil {
			slog.Warn("memory: cannot read recall stats", "target", target, "error", err)
			return t.refuse(ctx, s, toolListDreamMemories, "", "recall stats unavailable"), nil
		}
	}

	type row struct {
		ID             string     `json:"id"`
		Memory         string     `json:"memory"`
		CreatedAt      *time.Time `json:"createdAt"`
		UpdatedAt      *time.Time `json:"updatedAt"`
		Recalls        int        `json:"recalls"`
		LastRecalledAt *time.Time `json:"lastRecalledAt"`
	}
	out := make([]row, 0, len(ms))
	for _, m := range ms {
		st := stats[m.ID]
		out = append(out, row{m.ID, m.Memory, m.CreatedAt, m.UpdatedAt, st.Count, st.Last})
	}
	t.record(ctx, s, toolListDreamMemories, "", len(out), "")
	return jsonAny(map[string]any{"total": total, "memories": out}), nil
}

// -- writes -----------------------------------------------------------------------

// owned reads each id from mem0 and returns the memories in the order asked, or the
// refusal text for the first that is not the target's. Nothing is written by this: every
// write tool calls it for all of its ids before the first mem0 write, so a call with one
// foreign id changes nothing. A memory mem0 does not know is reported as not this dream's
// either — the caller learns nothing about ids it does not own.
//
// The returned memories carry mem0's own id, which is what every later step must use: the
// vector store may resolve a variant of an id (another letter case, say) to the same point,
// so the id the model sent is not safe for duplicate checks, recall lookups or change rows.
func (t memoryTools) owned(ctx context.Context, target string, ids []string) ([]mem0.Memory, string) {
	if t.mem == nil {
		return nil, errMem0NotConfigured.Error()
	}
	got := make([]mem0.Memory, 0, len(ids))
	for _, id := range ids {
		m, err := t.mem.Get(ctx, id)
		var se *mem0.StatusError
		switch {
		case err == nil && m.UserID == target && m.ID != "":
			got = append(got, m)
			continue
		case err == nil, errors.Is(err, mem0.ErrInvalidID), errors.As(err, &se) && se.Code == 404:
			return nil, fmt.Sprintf("memory %s is not this dream's to change", id)
		default:
			return nil, failureText(err)
		}
	}
	return got, ""
}

// idsOf lists the ids of memories, in order.
func idsOf(ms []mem0.Memory) []string {
	ids := make([]string, 0, len(ms))
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	return ids
}

// stringList reads an array-of-strings argument, dropping nothing: an element that is not
// a string makes the whole argument unusable, which the caller reports as missing.
func stringList(req mcp.CallToolRequest, name string) ([]string, bool) {
	raw, ok := req.GetArguments()[name].([]any)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// hasDuplicate reports whether any id appears twice.
func hasDuplicate(ids []string) bool {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			return true
		}
		seen[id] = true
	}
	return false
}

// recordChanges writes the change rows of one step. Like record it never alters the
// answer: the memories have already changed, and failing the call now would only make the
// dreamer retry a change that is done.
func (t memoryTools) recordChanges(ctx context.Context, s agentScope, target, tool, reason string, cs []activity.Change) {
	if t.log == nil {
		return
	}
	for i := range cs {
		cs[i].Dreamer, cs[i].Target, cs[i].InvocationID, cs[i].Reason = s.agent, target, s.invocation, reason
		cs[i].Tool = tool
	}
	if err := t.log.RecordChanges(ctx, cs); err != nil {
		slog.Warn("memory: cannot record dream changes", "dreamer", s.agent, "tool", tool, "count", len(cs), "error", err)
	}
}

func (t memoryTools) updateMemory(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, target, refused := t.dreamScope(ctx, toolUpdateMemory)
	if refused != nil {
		return refused, nil
	}
	id, text, reason := req.GetString("id", ""), req.GetString("text", ""), strings.TrimSpace(req.GetString("reason", ""))
	for _, arg := range []struct{ name, value string }{{"id", id}, {"text", strings.TrimSpace(text)}, {"reason", reason}} {
		if arg.value == "" {
			return t.refuse(ctx, s, toolUpdateMemory, id, fmt.Sprintf("required argument %q is missing", arg.name)), nil
		}
	}

	found, failure := t.owned(ctx, target, []string{id})
	if failure != "" {
		return t.refuse(ctx, s, toolUpdateMemory, id, failure), nil
	}
	before := found[0]
	id = before.ID
	if _, err := t.mem.Update(ctx, id, text); err != nil {
		return t.refuse(ctx, s, toolUpdateMemory, id, failureText(err)), nil
	}
	t.recordChanges(ctx, s, target, toolUpdateMemory, reason, []activity.Change{{MemoryID: id, Before: before.Memory, After: text}})
	t.record(ctx, s, toolUpdateMemory, id, 1, "")
	return jsonAny(map[string]any{"updated": id}), nil
}

func (t memoryTools) mergeMemories(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, target, refused := t.dreamScope(ctx, toolMergeMemories)
	if refused != nil {
		return refused, nil
	}
	survivor, text, reason := req.GetString("survivor_id", ""), req.GetString("text", ""), strings.TrimSpace(req.GetString("reason", ""))
	absorbed, haveAbsorbed := stringList(req, "absorbed_ids")
	switch {
	case survivor == "":
		return t.refuse(ctx, s, toolMergeMemories, "", `required argument "survivor_id" is missing`), nil
	case !haveAbsorbed:
		return t.refuse(ctx, s, toolMergeMemories, survivor, `required argument "absorbed_ids" is missing`), nil
	case strings.TrimSpace(text) == "":
		return t.refuse(ctx, s, toolMergeMemories, survivor, `required argument "text" is missing`), nil
	case reason == "":
		return t.refuse(ctx, s, toolMergeMemories, survivor, `required argument "reason" is missing`), nil
	case len(absorbed) > maxMergeAbsorbed:
		return t.refuse(ctx, s, toolMergeMemories, survivor, fmt.Sprintf("at most %d memories can be absorbed in one merge, got %d", maxMergeAbsorbed, len(absorbed))), nil
	case hasDuplicate(append([]string{survivor}, absorbed...)):
		// The survivor among the absorbed would be deleted right after it was rewritten,
		// and a repeated id would be deleted twice: both are a muddled call, not a merge.
		return t.refuse(ctx, s, toolMergeMemories, survivor, "survivor_id and absorbed_ids must be distinct memories"), nil
	}

	found, failure := t.owned(ctx, target, append([]string{survivor}, absorbed...))
	if failure != "" {
		return t.refuse(ctx, s, toolMergeMemories, survivor, failure), nil
	}
	// The distinct check again, on mem0's ids: two spellings of one id passed it above.
	if hasDuplicate(idsOf(found)) {
		return t.refuse(ctx, s, toolMergeMemories, survivor, "survivor_id and absorbed_ids must be distinct memories"), nil
	}
	survivor = found[0].ID
	if _, err := t.mem.Update(ctx, survivor, text); err != nil {
		return t.refuse(ctx, s, toolMergeMemories, survivor, failureText(err)), nil
	}

	// Every row of a merge is tool "merge_memories": the survivor's rewrite is part of
	// the merge, not a separate sharpening, and the rows are what an undo reads.
	changes := []activity.Change{{MemoryID: survivor, Before: found[0].Memory, After: text}}
	var done, left []string
	failure = ""
	absorbedIDs := idsOf(found[1:])
	for i, m := range found[1:] {
		if err := t.mem.Delete(ctx, m.ID); err != nil {
			failure, left = failureText(err), absorbedIDs[i:]
			break
		}
		done = append(done, m.ID)
		changes = append(changes, activity.Change{MemoryID: m.ID, Before: m.Memory})
	}
	t.recordChanges(ctx, s, target, toolMergeMemories, reason, changes)
	if failure != "" {
		msg := fmt.Sprintf("%s; survivor %s was rewritten, absorbed: %s; not absorbed: %s",
			failure, survivor, strings.Join(done, ", "), strings.Join(left, ", "))
		return t.refuse(ctx, s, toolMergeMemories, survivor, msg), nil
	}
	t.record(ctx, s, toolMergeMemories, survivor, len(changes), "")
	return jsonAny(map[string]any{"survivor": survivor, "absorbed": done}), nil
}

func (t memoryTools) deleteMemories(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, target, refused := t.dreamScope(ctx, toolDeleteMemories)
	if refused != nil {
		return refused, nil
	}
	ids, haveIDs := stringList(req, "ids")
	reason := strings.TrimSpace(req.GetString("reason", ""))
	label := strings.Join(ids, ",")
	switch {
	case !haveIDs:
		return t.refuse(ctx, s, toolDeleteMemories, "", `required argument "ids" is missing`), nil
	case reason == "":
		return t.refuse(ctx, s, toolDeleteMemories, label, `required argument "reason" is missing`), nil
	case hasDuplicate(ids):
		return t.refuse(ctx, s, toolDeleteMemories, label, "ids must be distinct memories"), nil
	case t.log == nil:
		// The cap and the recall protection both live in the log; without it neither can
		// be enforced, and a forget that cannot be limited does not happen.
		return t.refuse(ctx, s, toolDeleteMemories, label, "activity log is not configured"), nil
	}

	// The checks run in the order a caller can fix them: whose, then protected, then the cap.
	found, failure := t.owned(ctx, target, ids)
	if failure != "" {
		return t.refuse(ctx, s, toolDeleteMemories, label, failure), nil
	}
	// From here on only mem0's own ids: a variant spelling must not slip past the
	// distinct check or the recall lookup.
	ids = idsOf(found)
	if hasDuplicate(ids) {
		return t.refuse(ctx, s, toolDeleteMemories, label, "ids must be distinct memories"), nil
	}
	now := time.Now()
	stats, err := t.log.RecallStats(ctx, target, ids)
	if err != nil {
		slog.Warn("memory: cannot read recall stats", "target", target, "error", err)
		return t.refuse(ctx, s, toolDeleteMemories, label, "recall stats unavailable"), nil
	}
	var recalled []string
	for _, id := range ids {
		if last := stats[id].Last; last != nil && now.Sub(*last) < recallWindow {
			recalled = append(recalled, id)
		}
	}
	if len(recalled) > 0 {
		return t.refuse(ctx, s, toolDeleteMemories, label, fmt.Sprintf("recalled within the last %d days, not forgotten: %s", recallWindowDays, strings.Join(recalled, ", "))), nil
	}

	// From here the count, the deletes and the change rows are one step: the next call's
	// count has to include this call's rows. A failure to record means that delete does not
	// count toward the cap — accepted, since recording never changes a tool's answer.
	forgetMu.Lock()
	defer forgetMu.Unlock()

	all, err := t.targetMemories(ctx, target)
	if err != nil {
		return t.refuse(ctx, s, toolDeleteMemories, label, failureText(err)), nil
	}
	limitToday := forgetCap(len(all))
	if limitToday == 0 {
		return t.refuse(ctx, s, toolDeleteMemories, label, "nothing to forget"), nil
	}
	forgotten, err := t.log.ForgottenSince(ctx, target, now.Add(-forgetWindow))
	if err != nil {
		slog.Warn("memory: cannot count forgotten memories", "target", target, "error", err)
		return t.refuse(ctx, s, toolDeleteMemories, label, "change log unavailable"), nil
	}
	if forgotten+len(ids) > limitToday {
		return t.refuse(ctx, s, toolDeleteMemories, label, fmt.Sprintf("forget cap reached: %d of %d left today", max(0, limitToday-forgotten), limitToday)), nil
	}

	var changes []activity.Change
	failure = ""
	for _, m := range found {
		if err := t.mem.Delete(ctx, m.ID); err != nil {
			failure = failureText(err)
			break
		}
		changes = append(changes, activity.Change{MemoryID: m.ID, Before: m.Memory})
	}
	t.recordChanges(ctx, s, target, toolDeleteMemories, reason, changes)
	if failure != "" {
		return t.refuse(ctx, s, toolDeleteMemories, label, fmt.Sprintf("%s; forgot %d of %d", failure, len(changes), len(ids))), nil
	}
	t.record(ctx, s, toolDeleteMemories, label, len(changes), "")
	forgottenIDs := make([]string, 0, len(changes))
	for _, c := range changes {
		forgottenIDs = append(forgottenIDs, c.MemoryID)
	}
	return jsonAny(map[string]any{"forgotten": forgottenIDs}), nil
}

// jsonAny is a successful answer holding any value as JSON text.
func jsonAny(v any) *mcp.CallToolResult {
	body, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError("could not encode the answer")
	}
	return mcp.NewToolResultText(string(body))
}
