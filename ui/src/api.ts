// The one place the memory console's routes become calls.
//
// Every function takes the HTTP client the console binds to
// `/api/v1/plugins/memory/api` — `usePluginContext().api` — and asks it for the
// plugin's own path: `api.get("/summaries")`, never a path with the plugin id in
// it. The client builds the full URL off the console's own base URL, so a console
// served under a sub-path works without anything here knowing about it.
//
// The reply types are copied from the JSON the Go handlers in internal/api
// write, field for field: a `*time.Time` goes out as `string | null`, a
// `[]T` always goes out as a list (never missing), and `source` is one of the
// two words the handlers pin. If a handler's body changes, this file is the
// console's notice — nothing else types these responses.

// MemoryApi is the slice of the SDK's HttpClient these routes use: the console's
// views are reads, and the setup wizard adds the three POSTs — plan, apply, and the
// per-install repair and remove. The `get` and `post` are HttpClient's with their
// type parameters erased to `any` — exactly what a client that answers JSON is; the
// concrete reply types live on the functions below, which are the only callers.
// Naming only these methods is also what lets a test hand in a fake that carries
// nothing but them.
export interface MemoryApi {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- the client answers JSON; the concrete reply types are asserted by the functions below, the only callers.
  get(path: string, init?: { query?: Record<string, string> }): Promise<any>;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- ditto.
  post(path: string, body?: unknown): Promise<any>;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- ditto.
  put(path: string, body?: unknown): Promise<any>;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- ditto.
  delete(path: string): Promise<any>;
  // New consoles expose WebSocket subscriptions on the same API client, although
  // the published @ainsel/plugin-sdk 1.1.0 types do not declare them yet. Older
  // consoles do not, so callers must feature-detect this optional capability.
  openWebSocket?(path: string, protocols?: string[]): WebSocket;
}

// -- the bodies, as internal/api writes them -----------------------------------------

// Memory is one stored memory (`memoryView`). Score is a number only on a search
// result — a listed memory has no relevance, which is not the same as zero.
// CreatedAt/UpdatedAt are RFC3339 when mem0 gave one. Recalls counts how often this
// agent's own search handed the memory back, and lastRecalledAt is null for a memory
// never recalled — "never", which is not the same as a count that was not made.
export interface Memory {
  id: string;
  agent: string; // the mem0 user_id, always an agent's resource id (ruling M1)
  memory: string;
  score: number | null;
  createdAt: string | null;
  updatedAt: string | null;
  recalls: number;
  lastRecalledAt: string | null;
}

// MemoriesResponse is GET /memories: one agent's memories, and the agent they
// belong to echoed back so an empty list can still say whose it is.
export interface MemoriesResponse {
  agent: string;
  memories: Memory[];
  // When recalls started being recorded (RFC3339), null when the plugin has no store.
  // A memory older than this with no recalls was not necessarily never recalled.
  recallTrackingSince: string | null;
}

// agentLabel is how the console names an agent: its display name, or its id when
// it has none. Never use it as a key — two agents may share a display name.
export function agentLabel(
  summary: Pick<AgentSummary, 'agent' | 'name'>,
): string {
  return summary.name || summary.agent;
}

// AgentSummary is one agent's counts (summaryView). An agent that never used
// memory is a row of zeros with lastUsed null — "never", not "unknown".
export interface AgentSummary {
  // agent is the identity: the id memories are filed under, and the option value.
  agent: string;
  // name is the hub's display name — a label only, empty when the hub has none.
  name: string;
  searches: number;
  stores: number;
  lists: number;
  lastUsed: string | null;
}

// SummaryAgent is one /summaries row. Memories comes from mem0's aggregate
// entity counts, independently of the activity counts above.
export interface SummaryAgent extends AgentSummary {
  memories: number;
}

// SummariesResponse is GET /summaries: every agent the caller may read, with
// its activity and stored-memory counts. Since echoes the window the activity
// counts cover (RFC3339) and is null for the whole history, so the page can
// show what it actually asked about.
export interface SummariesResponse {
  since: string | null;
  agents: SummaryAgent[];
}

// ActivitySource is where an entry came from: the plugin's own log, or a
// reconstruction from the run's transcript (a run from before this plugin). The
// invocation panel labels a transcript entry "from transcript" because of this.
export type ActivitySource = 'plugin' | 'transcript';

// ActivityEntry is one memory call from either source (activityView). Id is the
// activity row's id and 0 for a transcript entry, which has no row behind it.
// Error is empty for a call that worked.
export interface ActivityEntry {
  id: number;
  agent: string;
  invocationId: string;
  tool: string;
  text: string; // the query or content, truncated to 500 chars at the log
  resultCount: number;
  ok: boolean;
  error: string;
  at: string; // RFC3339
}

// ActivityResponse is GET /invocations/{id}/activity.
export interface ActivityResponse {
  source: ActivitySource;
  entries: ActivityEntry[];
}

// DreamChange is one edit a dreamer made (GET /invocations/{id}/changes). Tool is
// update_memory (sharpened), merge_memories (merged: the survivor has the new text
// in `after`, an absorbed memory has an empty one) or delete_memories (forgotten).
export interface DreamChange {
  id: number;
  dreamer: string;
  target: string;
  invocationId: string;
  tool: string;
  memoryId: string;
  before: string;
  after: string;
  reason: string;
  at: string; // RFC3339
}

export interface ChangesResponse {
  changes: DreamChange[];
}

// PersonaSummaryResponse is GET /personas/{id}/summary: one summary row per
// agent that uses the persona, and the persona echoed back so an empty list can
// still say whose it is.
export interface PersonaSummaryResponse {
  persona: string;
  agents: AgentSummary[];
}

// -- the calls -------------------------------------------------------------------------

// Every route is a GET through the console's client; naming only that method
// keeps a caller able to hand in the real HttpClient or a test's fake, while
// the signatures below pin what each route answers.

// GetMemories lists one agent's memories, or searches them when q is set
// (the route answers a q the same way the search tool would). limit is the
// route's own page size when left unset: 20, capped at 100.
export function getMemories(
  api: MemoryApi,
  params: { agent: string; q?: string; limit?: number },
): Promise<MemoriesResponse> {
  const { agent, q, limit } = params;
  return api.get('/memories', { query: queryParams({ agent, q, limit }) });
}

// GetSummaries is the overview: every readable agent's counts, over an optional
// window ("7d" or RFC3339, as parseSince reads it).
export function getSummaries(
  api: MemoryApi,
  params: { since?: string } = {},
): Promise<SummariesResponse> {
  return api.get('/summaries', { query: queryParams(params) });
}

// GetInvocationActivity is one run's memory calls, and which source answered.
export function getInvocationActivity(
  api: MemoryApi,
  invocationId: string,
): Promise<ActivityResponse> {
  return api.get(`/invocations/${encodeURIComponent(invocationId)}/activity`);
}

// GetInvocationChanges is what one dream run changed, for the targets the caller may read.
export function getInvocationChanges(
  api: MemoryApi,
  invocationId: string,
): Promise<ChangesResponse> {
  return api.get(`/invocations/${encodeURIComponent(invocationId)}/changes`);
}

// GetPersonaSummary is one persona's panel: a summary row per agent using it.
export function getPersonaSummary(
  api: MemoryApi,
  personaId: string,
  params: { since?: string } = {},
): Promise<PersonaSummaryResponse> {
  return api.get(`/personas/${encodeURIComponent(personaId)}/summary`, {
    query: queryParams(params),
  });
}

// -- the setup wizard's bodies, as internal/api/setup.go writes them --------------------

// SetupAgentOption is one row of the wizard's picker (setupAgentView): the agent,
// the image wiring would attach to, the group whose grant the plugin needs, and
// whether a wiring already exists — the difference between "wire" and "re-apply".
export interface SetupAgentOption {
  id: string;
  name: string;
  imageId: string;
  groupId: string;
  installed: boolean;
}

// SetupInstall is one wiring as the install table remembers it (setup.Install).
// LastReconcile and Drift are the re-apply loop's pen: an empty drift since a recent
// lastReconcile is the healthy state. Go omits both when empty, so they are absent
// rather than blank here.
export interface SetupInstall {
  agentId: string;
  agentName: string;
  groupId: string;
  imageId: string;
  addedMcpServer: boolean;
  addedSkill: boolean;
  addedGrant: boolean;
  wiredAt: string;
  lastReconcile?: string;
  drift?: string;
}

// SetupOptionsResponse is GET /setup/options: the picker, the groups the plugin may
// act for, and the table of what is wired — one request, so the three cannot answer
// about three different moments.
export interface SetupOptionsResponse {
  agents: SetupAgentOption[];
  pluginGroups: string[];
  installs: SetupInstall[];
}

// SetupOp is one change the plan would make (setup.Op). Kind is "mcpServer", "tool",
// "grant" or "skill" — the MCP row is attached to the agent's image; the grant
// (mcp__plugin-memory in the agent's enabledTools) and the skill go to the agent itself
// (the hub moved skill grants off images at 530070a). Name is the
// row being attached; Detail is the sentence for the preview.
export interface SetupOp {
  agentId: string;
  agentName: string;
  kind: string;
  name: string;
  detail: string;
}

// SetupVerdict is the plan's judgement (setup.Verdict). A Go nil list arrives as
// null, so both are read as possibly-null lists, not as absent ones.
export interface SetupVerdict {
  blocking: string[] | null;
  warnings: string[] | null;
}

// SetupPlanResponse is POST /setup/plan — and the same shape rides back inside
// POST /setup/apply. The preview and the apply are the same function on the backend;
// this type is that promise on this side.
export interface SetupPlanResponse {
  ops: SetupOp[] | null;
  verdict: SetupVerdict;
}

// SetupOutcome is one agent's result of an apply (setup.Outcome). Error is empty
// for an agent that wired cleanly.
export interface SetupOutcome {
  agentId: string;
  applied: SetupOp[] | null;
  error?: string;
}

// SetupApplyResponse is POST /setup/apply: the ops that were planned and one
// outcome per agent.
export interface SetupApplyResponse {
  ops: SetupOp[] | null;
  outcomes: SetupOutcome[];
}

// SetupRemoveResponse is POST /setup/installs/{id}/remove: the row is gone
// (removed) and reverted names what came off the image — only what this wiring
// added, never a row a hand-wiring or another agent put there.
export interface SetupRemoveResponse {
  removed: boolean;
  reverted: string[];
  // excluded says the agent was also excluded, because memory for all agents was on
  // and would otherwise have wired it again.
  excluded?: boolean;
}

// GetSetupOptions is the wizard's first read.
export function getSetupOptions(api: MemoryApi): Promise<SetupOptionsResponse> {
  return api.get('/setup/options');
}

// PlanSetup is the preview: what an apply of this pick would change, and what
// blocks it. It writes nothing — the backend plans from a snapshot it reads now.
export function planSetup(
  api: MemoryApi,
  agentIds: string[],
): Promise<SetupPlanResponse> {
  return api.post('/setup/plan', { agentIds });
}

// ApplySetup makes the preview's changes. The backend re-reads and re-plans before
// it writes, so an apply of a stale pick fails closed rather than writing half of it.
export function applySetup(
  api: MemoryApi,
  agentIds: string[],
): Promise<SetupApplyResponse> {
  return api.post('/setup/apply', { agentIds });
}

// RepairSetup re-applies one wiring the loop or a hand-edit left behind.
export function repairSetup(
  api: MemoryApi,
  agentId: string,
): Promise<SetupApplyResponse> {
  return api.post(`/setup/installs/${encodeURIComponent(agentId)}/repair`, {});
}

// RemoveSetup takes one wiring back — exactly what it added.
export function removeSetup(
  api: MemoryApi,
  agentId: string,
): Promise<SetupRemoveResponse> {
  return api.post(`/setup/installs/${encodeURIComponent(agentId)}/remove`, {});
}

// -- memory for all agents, as internal/api writes it --------------------------------------

// MemorySettings is GET/PUT /setup/settings: the switch, and the agents the operator
// excluded by hand (name is the agent's name, or its id when it no longer exists).
export interface MemorySettings extends Partial<DreamingSettings> {
  memoryAll: boolean;
  excluded: { agentId: string; name: string }[];
  updatedAt?: string | null;
  updatedBy?: string;
}

// Ineligible is one agent the plugin will not give memory, with the reason in the
// backend's words: "dreamer", "managed elsewhere", "no group access", "excluded" or
// "no image". ManagedBy names whoever owns the wiring when the reason is "managed elsewhere".
export interface Ineligible {
  agentId: string;
  name: string;
  groupId: string;
  reason: string;
  managedBy?: string;
}

// EligibilityResponse is GET /setup/eligibility.
export interface EligibilityResponse {
  ineligible: Ineligible[];
  eligibleUnwired: number;
  wired: number;
}

export function getSettings(api: MemoryApi): Promise<MemorySettings> {
  return api.get('/setup/settings');
}

// SettingsPatch is the body of PUT /setup/settings. An absent field is left as it is.
// excludeAdd and excludeRemove are applied to the stored list on the server, so a page
// working from a stale read cannot drop exclusions it never saw; `excluded` replaces the
// whole list and the page never sends it.
//
// The dreaming fields ride the same PUT. `apiKey` is write-only: send it only when the
// operator typed one, and never keep it past the call.
export interface SettingsPatch {
  memoryAll?: boolean;
  dreamingOn?: boolean;
  provider?: string;
  model?: string;
  customUrl?: string;
  maxOutputTokens?: number;
  apiKey?: string;
  frequency?: DreamingFrequency;
  startTime?: string;
  startWeekday?: number;
  excluded?: string[];
  excludeAdd?: string[];
  excludeRemove?: string[];
}

// PutSettings sends only the fields that change.
export function putSettings(
  api: MemoryApi,
  patch: SettingsPatch,
): Promise<MemorySettings> {
  return api.put('/setup/settings', patch);
}

export function getEligibility(api: MemoryApi): Promise<EligibilityResponse> {
  return api.get('/setup/eligibility');
}

// -- dreaming, as internal/api/setup.go writes it ------------------------------------------

// DreamingFrequency is how often a round starts, as the backend takes it.
export type DreamingFrequency = 'daily' | 'every-2-days' | 'weekly';

// DreamingSettings is the dreaming half of the settings view. There is no key field: the
// key is write-only, `keySet` says whether one is stored, `keyUnreadable` that the stored
// one no longer opens, and `dreamingKeyConfigured` whether the plugin can seal one at all.
// startTime is "HH:MM" in UTC; startWeekday is 0..6 with 0 for Sunday, also UTC.
export interface DreamingSettings {
  dreamingOn: boolean;
  provider: string;
  model: string;
  customUrl: string;
  // 0 is the hub's default. Absent from a backend older than the field.
  maxOutputTokens?: number;
  keySet: boolean;
  dreamingKeyConfigured: boolean;
  keyUnreadable: boolean;
  frequency: DreamingFrequency;
  startTime: string;
  startWeekday: number;
}

// QueueState is where one dreamer stands in the queue.
export type QueueState = 'idle' | 'queued' | 'starting' | 'dreaming';

// RunOutcome is how a dream run ended.
export type RunOutcome =
  'done' | 'failed' | 'timed-out' | 'failed-to-start' | 'cancelled';

// LastRun is an agent's most recent dream (RFC3339 times, null while unset). eventId keys
// the console's event page and is "" when the hub sent none; durationSeconds is null
// while the run goes on or when it never started.
export interface LastRun {
  outcome: RunOutcome | string;
  startedAt: string | null;
  endedAt: string | null;
  durationSeconds: number | null;
  invocationId: string;
  eventId: string;
}

// DreamingAgentStatus is one dreamed agent in GET /setup/dreaming/status.
export interface DreamingAgentStatus {
  agentId: string;
  name: string;
  state: QueueState;
  position: number;
  since: string | null;
  lastRun: LastRun | null;
}

// DreamingStatus is GET /setup/dreaming/status. currentRound is null between rounds.
export interface DreamingStatus {
  agents: DreamingAgentStatus[];
  nextRoundAt: string | null;
  currentRound: {
    id: number;
    startedAt: string;
    done: number;
    total: number;
  } | null;
}

export interface DreamingTotals {
  runs: number;
  merged: number;
  sharpened: number;
  forgotten: number;
  timedOut: number;
  failedToStart: number;
}

// DreamingNight is one UTC day, present even when nothing happened.
export interface DreamingNight {
  day: string;
  merged: number;
  sharpened: number;
  forgotten: number;
}

export interface DreamingAgentMetrics {
  agentId: string;
  name: string;
  lastRun: LastRun | null;
  memoriesNow: number;
  memoryDelta: number;
  merged: number;
  sharpened: number;
  forgotten: number;
  forgetCap: number;
  recalledShare: number; // 0..1
}

// DreamingMetrics is GET /setup/dreaming/metrics?days=N; `days` echoes the window used.
export interface DreamingMetrics {
  days: number;
  totals: DreamingTotals;
  nights: DreamingNight[];
  agents: DreamingAgentMetrics[];
}

// RunDreaming starts a round (no agentId) or moves one agent to the front of the queue.
// Answers 202; 409 "dreaming is off", 404 "the agent has no dreamer".
export function runDreaming(
  api: MemoryApi,
  agentId?: string,
): Promise<{ queued: boolean }> {
  return api.post(
    '/setup/dreaming/run',
    agentId === undefined ? {} : { agentId },
  );
}

export function getDreamingStatus(api: MemoryApi): Promise<DreamingStatus> {
  return api.get('/setup/dreaming/status');
}

export function getDreamingMetrics(
  api: MemoryApi,
  days = 30,
): Promise<DreamingMetrics> {
  return api.get('/setup/dreaming/metrics', { query: { days: String(days) } });
}

// -- what a call leaves behind, as every view reads it -----------------------------------

// FailureMessage is the plugin's one reading of a rejected call, so the phrase a
// view shows for a failure cannot drift between views.
//
// The console's client rejects with an error carrying `status` (its ApiError);
// this plugin may not import that class, so the status is read structurally.
//
// What the backend said comes first. Every route in internal/api answers a failure
// with one fixed phrase naming the store that did not answer — "mem0 unreachable"
// for the store the memories live in, "hub unavailable" for the one that knows
// which agents there are — and the console's client hands that phrase over as
// `message`. Repeating it is what keeps the same fault in the same words in every
// view. A 502 on its own is not a fact about mem0: on the run and persona panels it
// can only be the hub, and naming the wrong system is worst at the moment an
// operator is diagnosing an outage.
//
// The view's own words are for a rejection with nothing to show: one that never
// came through the console's client (no status — the network, an aborted request),
// or came with a status and no phrase with it. There 502 keeps its old reading,
// because a 502 that said nothing is a store that would not reply.
export function failureMessage(error: unknown, fallback: string): string {
  const status = statusOf(error);
  // Nothing to name the failure by beyond the view's own words.
  if (status === undefined) return fallback;

  const phrase = phraseOf(error);
  if (phrase !== null) return phrase;

  return status === 502 ? 'mem0 unreachable' : fallback;
}

// statusOf is the status a rejected call came back with, and nothing for an error that never
// reached an answer: a network failure has no status, and its message ("Failed to fetch") is
// not a phrase about this plugin's stores.
function statusOf(error: unknown): number | undefined {
  if (typeof error !== 'object' || error === null || !('status' in error))
    return undefined;
  const status = (error as { status?: unknown }).status;
  return typeof status === 'number' ? status : undefined;
}

// phraseOf is the words that came back with the failure, and nothing when the answer brought
// none: an error's `message` is an empty string more often than a careful one, and a blank
// notice is worse than the view's own sentence.
function phraseOf(error: unknown): string | null {
  if (typeof error !== 'object' || error === null || !('message' in error))
    return null;
  const message = (error as { message?: unknown }).message;
  return typeof message === 'string' && message.trim() !== '' ? message : null;
}

// FormatInstant turns the RFC3339 a call answered with into something a register
// cell can hold: date and time to the minute. Nothing locale-dependent — the cell
// should say the same thing in every console, and tests and operators should read
// the same string. A null (a mem0 that dated nothing, an agent that never used
// memory) is the em dash: not a made-up time, and not an empty cell.
//
// A Go zero time is that same absence arriving a different way. A date carried out
// of a handler as a `time.Time` rather than a `*time.Time` has no way to say "there
// was none", so a store that dated nothing answers with year 1 — and a cell reading
// "0001-01-01 00:00" is worse than a blank one, because it looks like a date. It gets
// the em dash a null gets.
export function formatInstant(value: string | null): string {
  if (value === null || value.startsWith(GO_ZERO_TIME_PREFIX)) return '—';
  return `${value.slice(0, 10)} ${value.slice(11, 16)}`;
}

// GO_ZERO_TIME_PREFIX is the front of Go's zero time: `time.Time{}.Format(time.RFC3339)` is
// "0001-01-01T00:00:00Z", and the same instant in a written-out zone offset keeps the same
// front. No date a memory could carry starts in year 1, so the front is enough to name it.
const GO_ZERO_TIME_PREFIX = '0001-';

// queryParams drops the parameters that were not given, so an unset `q` is
// absent rather than the empty string — which the memories route would read as
// a search for nothing, not a list. Numbers arrive as strings because the
// client's query is a Record<string, string>.
function queryParams(
  params: Record<string, string | number | undefined>,
): Record<string, string> {
  const query: Record<string, string> = {};
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined) query[key] = String(value);
  }
  return query;
}
