package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreammetrics"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// NewSetup serves the setup wizard's routes: the options the picker shows, the plan
// the preview shows, the apply that writes, and the install table with its repair
// and remove.
//
// Every route is admin-only, and the gate comes before anything else reads: these
// routes write platform resources — other people's agents' images — and the plugin's
// own identity may write everywhere, so the caller's identity is the only one worth
// answering as. A request with no credential is refused (401) rather than served as
// the plugin; a credential that is not a site administrator's user is refused (403).
// The hub remains the authority on the writes themselves: an admin the group owner
// has blocked still gets the hub's refusal on the apply.
//
// The plan and the apply are the same function over the same snapshot type — the
// preview cannot promise a change the apply would not make, because there is no
// second implementation of "what is missing" to drift.
//
// kick wakes the reconcile loop; the settings route sends on it without blocking when
// memory-for-all is switched on or the exclusions change, so the next pass does not wait
// for the next tick. Nil is a plugin with no loop.
//
// memSettings, when present, also makes Remove exclude the agent while memory-for-all
// is on — otherwise the loop would wire it again on its next pass.
//
// dreaming carries what the dreaming routes need beyond the settings: the box that seals
// the provider key, the queue driver that run-now talks to and the queue's store. Nil is a
// plugin with no dreaming: the settings still read and write, but a key cannot be sealed,
// dreaming cannot be turned on, and the run and status routes answer 503.
func NewSetup(hub setup.Hub, store *setup.Store, binds *dream.Store, memSettings *settings.Store, dreaming *Dreaming, kick chan<- struct{}) http.Handler {
	// A store that cannot be opened is a wizard with no memory of what it wired —
	// every one of these routes reads or writes that table, so the whole prefix
	// answers what is missing rather than half-working.
	if store == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "install table unavailable")
		})
	}

	mux := http.NewServeMux()

	// options is the picker's read: every agent the caller may read that sits in a
	// group the plugin may act for, with the image and group each runs on, the
	// plugin's group access, and the installs table. One read because the wizard's
	// first screen needs all three together — an agent list without the group
	// access beside it would let the operator pick an agent the plan must block,
	// and the group access is what the filter drops those agents on: an agent in a
	// group the plugin may not act for cannot be kept wired, so the picker does not
	// offer it. The filter is pre-selection, not the gate — Plan still blocks such
	// an agent, because a grant can be revoked between this read and an apply.
	mux.HandleFunc("GET /api/setup/options", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			agents, err := hub.ListAgents(ctx, cred)
			if err != nil {
				return err
			}
			groups, err := hub.PluginGroups(ctx)
			if err != nil {
				return err
			}
			installs, err := store.List(ctx)
			if err != nil {
				return err
			}
			installed := make(map[string]bool, len(installs))
			for _, in := range installs {
				installed[in.AgentID] = true
			}
			views := make([]setupAgentView, 0, len(agents))
			for _, a := range agents {
				// Only agents the plugin may act for: an agent outside the plugin's
				// groups is one the plan must block, and an agent with no group at all
				// is in no group's list either. Already-wired agents in a revoked group
				// leave the picker but stay in the installs table below — Remove stays
				// available for them.
				if !setup.Contains(groups, a.GroupID) {
					continue
				}
				views = append(views, setupAgentView{
					AgentState: a,
					Installed:  installed[a.ID],
				})
			}
			writeJSON(w, http.StatusOK, struct {
				Agents       []setupAgentView `json:"agents"`
				PluginGroups []string         `json:"pluginGroups"`
				Installs     []setup.Install  `json:"installs"`
			}{views, groups, installs})
			return nil
		})
	})

	mux.HandleFunc("POST /api/setup/plan", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			in, err := decodeInput(r)
			if err != nil {
				return err
			}
			// The preview reads fresh and writes nothing. It is the same Plan the
			// apply will run again after its own fresh read — this call is the
			// operator's look, not the apply's promise.
			snap, err := setup.BuildSnapshot(ctx, hub, cred, in.AgentIDs, callerWritableGroups(caller), caller.IsAdmin)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, setup.Plan(in, snap))
			return nil
		})
	})

	mux.HandleFunc("POST /api/setup/apply", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			in, err := decodeInput(r)
			if err != nil {
				return err
			}
			plan, outcomes, err := setup.Apply(ctx, hub, store, cred, in, callerWritableGroups(caller), caller.IsAdmin)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, struct {
				Ops      []setup.Op      `json:"ops"`
				Outcomes []setup.Outcome `json:"outcomes"`
			}{plan.Ops, outcomes})
			return nil
		})
	})

	mux.HandleFunc("GET /api/setup/installs", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			installs, err := store.List(ctx)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, struct {
				Installs []setup.Install `json:"installs"`
			}{installs})
			return nil
		})
	})

	// repair is an apply for one agent — the same re-read, the same plan, the same
	// writes. It is the button for "this one looks wrong", and it cannot make a
	// different kind of change than the wizard's apply, because it is that apply.
	mux.HandleFunc("POST /api/setup/installs/{agentId}/repair", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			agentID := r.PathValue("agentId")
			row, err := store.Get(ctx, agentID)
			if err != nil {
				return err
			}
			if row.AgentID == "" {
				// Repairing a wiring that was never made is the 404 it is: there is
				// nothing here to repair, and an apply that silently wired a fresh
				// agent off a repair button would be a different action than the one
				// was asked for.
				return setup.ErrNotInstalled
			}
			plan, outcomes, err := setup.Apply(ctx, hub, store, cred, setup.Input{AgentIDs: []string{agentID}}, callerWritableGroups(caller), caller.IsAdmin)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, struct {
				Ops      []setup.Op      `json:"ops"`
				Outcomes []setup.Outcome `json:"outcomes"`
			}{plan.Ops, outcomes})
			return nil
		})
	})

	// remove takes back what this row's flags say the wiring added — and only that,
	// and only when no other install of the same image still claims it. It never
	// deletes an agent or an image: the wiring is the plugin's to undo, the agent
	// never was.
	mux.HandleFunc("POST /api/setup/installs/{agentId}/remove", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			agentID := r.PathValue("agentId")
			reverted, err := setup.Remove(ctx, hub, store, binds, cred, agentID)
			if err != nil {
				return err
			}
			// With memory for all agents on, the next auto-wire pass would wire the agent
			// straight back, within minutes. Removing it then means excluding it too.
			excluded, err := excludeIfMemoryAll(ctx, memSettings, caller.Sub, agentID)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, struct {
				Removed  bool     `json:"removed"`
				Reverted []string `json:"reverted"`
				Excluded bool     `json:"excluded"`
			}{true, reverted, excluded})
			return nil
		})
	})

	registerSettings(mux, hub, store, binds, memSettings, dreaming, kick)

	return mux
}

// excludeIfMemoryAll adds the agent to the exclusions when memory for all agents is on,
// and reports whether it is on (so the agent is excluded). The switch is read first so
// a remove with it off leaves the settings row and its who-changed-it stamp alone; the
// update decides again on what it reads in its own transaction. Nil settings is off.
func excludeIfMemoryAll(ctx context.Context, memSettings *settings.Store, by, agentID string) (bool, error) {
	if memSettings == nil {
		return false, nil
	}
	cur, err := memSettings.Get(ctx)
	if err != nil || !cur.MemoryAll {
		return false, err
	}
	excluded := false
	_, err = memSettings.Update(ctx, by, func(s *settings.Settings) {
		if s.MemoryAll && !setup.Contains(s.Excluded, agentID) {
			s.Excluded = append(s.Excluded, agentID)
		}
		excluded = s.MemoryAll
	})
	return excluded, err
}

// setupAgentView is one agent as the picker shows it: the state setup reads, plus
// whether this plugin already has a wiring for it — the difference between "wire"
// and "re-apply" on the button.
type setupAgentView struct {
	setup.AgentState
	Installed bool `json:"installed"`
}

// setupGate is the gate every route passes through: a credential or nothing, a
// user's admin credential or nothing, and only then the handler — with the
// caller's credential on the context and in hand, because every hub call a setup
// route makes is made as the admin who asked.
func setupGate(w http.ResponseWriter, r *http.Request, handler func(context.Context, string, *hubpkg.Caller) error) {
	credential := hubpkg.CredentialFromRequest(r)
	if credential == "" {
		writeError(w, http.StatusUnauthorized, "missing credential")
		return
	}
	caller, ok := hubpkg.CallerFromRequest(r)
	if !ok || caller.Kind != "user" || !caller.IsAdmin {
		writeError(w, http.StatusForbidden, "admin only")
		return
	}
	ctx := hubpkg.WithCredential(r.Context(), credential)
	if err := handler(ctx, credential, &caller); err != nil {
		writeSetupFailure(w, err)
	}
}

// callerWritableGroups are the groups the caller may write — owner or writer. The
// plan blocks an agent outside them so the preview does not promise a write the hub
// will refuse; the hub stays the authority, because a role list read from the
// context is a snapshot of a permission that can change under it. A site admin may
// write every group regardless of this list — the hub grants admins write — which is
// what caller.IsAdmin carries alongside it.
func callerWritableGroups(caller *hubpkg.Caller) []string {
	var ids []string
	for _, g := range caller.Groups {
		if g.Role == "owner" || g.Role == "writer" {
			ids = append(ids, g.ID)
		}
	}
	return ids
}

// decodeInput reads the {agentIds} body. An empty pick is a refusal, not a no-op:
// "apply nothing" arriving as a request is almost certainly a UI that lost the
// selection, and refusing says so.
func decodeInput(r *http.Request) (setup.Input, error) {
	var in setup.Input
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return setup.Input{}, badRequest("invalid body")
	}
	if len(in.AgentIDs) == 0 {
		return setup.Input{}, badRequest("at least one agent is required")
	}
	return in, nil
}

// writeSetupFailure answers a setup route's failure. Two are the route's own — the
// block reads as the 400 whose message names each reason, and "no install for this
// agent" reads as the 404 it is — and everything else goes through the same mapping
// every other route uses, so a hub refusal and a hub that is down keep answering the
// same here as they do everywhere else in this plugin.
func writeSetupFailure(w http.ResponseWriter, err error) {
	var blocked *setup.BlockedError
	if errors.As(err, &blocked) {
		writeError(w, http.StatusBadRequest, blocked.Error())
		return
	}
	if errors.Is(err, setup.ErrNotInstalled) {
		writeError(w, http.StatusNotFound, "no install for this agent")
		return
	}
	writeFailure(w, err)
}

// excludedView is one excluded agent as the console lists it. An id the hub no longer
// lists keeps its row, named "unknown": the exclusion is stored by id and must stay
// visible and removable after its agent is gone.
type excludedView struct {
	AgentID string `json:"agentId"`
	Name    string `json:"name"`
}

// maxSettingsBody caps a settings PUT. The body is a switch and a few lists of agent
// ids; anything near this size is not a settings change.
const maxSettingsBody = 64 << 10

// Dreaming is what the dreaming routes need beyond the settings store.
type Dreaming struct {
	Box    *secret.Box
	Driver *dreamqueue.Driver
	Queue  *dreamqueue.Store
	// Activity holds the change log and the memory-count snapshots the metrics route
	// reads. Nil answers the metrics route with 503.
	Activity *activity.Store
}

// settingsView is the response of the settings routes. It is built field by field and
// never from settings.Settings: that type holds the sealed key, and this one must be
// unable to carry it. The key is reported only as keySet, whether this plugin can seal
// one at all (dreamingKeyConfigured) and whether the stored one no longer opens
// (keyUnreadable).
type settingsView struct {
	MemoryAll bool           `json:"memoryAll"`
	Excluded  []excludedView `json:"excluded"`
	UpdatedAt time.Time      `json:"updatedAt"`
	UpdatedBy string         `json:"updatedBy"`

	DreamingOn            bool   `json:"dreamingOn"`
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	CustomURL             string `json:"customUrl"`
	MaxOutputTokens       int    `json:"maxOutputTokens"`
	KeySet                bool   `json:"keySet"`
	DreamingKeyConfigured bool   `json:"dreamingKeyConfigured"`
	KeyUnreadable         bool   `json:"keyUnreadable"`
	Frequency             string `json:"frequency"`
	StartTime             string `json:"startTime"`
	StartWeekday          int    `json:"startWeekday"`
}

// errNoDreamingKey is the refusal for anything that needs to seal or use the provider key
// when the plugin has no DREAMING_KEY.
var errNoDreamingKey = &answerError{status: http.StatusConflict, message: "dreaming key not configured"}

// dreamingFieldsDiffer reports whether anything dreaming-related changed, the key included.
func dreamingFieldsDiffer(a, b settings.Settings) bool {
	a, b = a.Normalize(), b.Normalize()
	return a.DreamingOn != b.DreamingOn || a.Provider != b.Provider || a.Model != b.Model ||
		a.CustomURL != b.CustomURL || a.MaxOutputTokens != b.MaxOutputTokens || a.KeyVersion != b.KeyVersion || a.Frequency != b.Frequency ||
		a.StartTime != b.StartTime || a.StartWeekday != b.StartWeekday
}

// registerSettings mounts the platform-wide memory settings and the eligibility
// read behind the same admin gate as the rest of the wizard.
func registerSettings(mux *http.ServeMux, hub setup.Hub, store *setup.Store, binds *dream.Store, memSettings *settings.Store, dreaming *Dreaming, kick chan<- struct{}) {
	if memSettings == nil {
		unavailable := func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "settings unavailable")
		}
		mux.HandleFunc("/api/setup/settings", unavailable)
		mux.HandleFunc("/api/setup/eligibility", unavailable)
		registerDreamingRoutes(mux, hub, binds, nil)
		return
	}
	var box *secret.Box
	if dreaming != nil {
		box = dreaming.Box
	}

	// view names the excluded ids from the admin-credential listing. A hub that is
	// not there, or a listing that fails, names everything "unknown" rather than
	// failing the settings read: the toggle must stay usable.
	view := func(ctx context.Context, cred string, v settings.Settings) settingsView {
		names := map[string]string{}
		if hub != nil && len(v.Excluded) > 0 {
			if agents, _, err := hub.ListAgentsComplete(ctx, cred); err == nil {
				for _, a := range agents {
					names[a.ID] = a.Name
				}
			}
		}
		n := v.Normalize()
		out := settingsView{MemoryAll: v.MemoryAll, Excluded: make([]excludedView, 0, len(v.Excluded)), UpdatedAt: v.UpdatedAt, UpdatedBy: v.UpdatedBy,
			DreamingOn: v.DreamingOn, Provider: v.Provider, Model: v.Model, CustomURL: v.CustomURL, MaxOutputTokens: v.MaxOutputTokens,
			KeySet: v.KeySet(), DreamingKeyConfigured: box != nil,
			Frequency: n.Frequency, StartTime: n.StartTime, StartWeekday: v.StartWeekday}
		if v.KeySet() && box != nil {
			// Opened only to learn whether it still opens; the plain key goes nowhere.
			_, err := box.Open(v.KeyCipher, v.KeyNonce)
			out.KeyUnreadable = err != nil
		}
		for _, id := range v.Excluded {
			name, ok := names[id]
			if !ok {
				name = "unknown"
			}
			out.Excluded = append(out.Excluded, excludedView{id, name})
		}
		return out
	}

	mux.HandleFunc("GET /api/setup/settings", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			v, err := memSettings.Get(ctx)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, view(ctx, cred, v))
			return nil
		})
	})

	mux.HandleFunc("PUT /api/setup/settings", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			// Pointers tell an absent field (kept) from a present one (replaced).
			// excludeAdd and excludeRemove are deltas against the stored list, applied
			// in the same transaction that reads it, so a console working from a stale
			// or failed read cannot overwrite exclusions it never saw. They apply after
			// a full "excluded", add first, then remove.
			var in struct {
				MemoryAll     *bool     `json:"memoryAll"`
				Excluded      *[]string `json:"excluded"`
				ExcludeAdd    []string  `json:"excludeAdd"`
				ExcludeRemove []string  `json:"excludeRemove"`

				DreamingOn      *bool   `json:"dreamingOn"`
				Provider        *string `json:"provider"`
				Model           *string `json:"model"`
				CustomURL       *string `json:"customUrl"`
				MaxOutputTokens *int    `json:"maxOutputTokens"`
				APIKey          *string `json:"apiKey"`
				Frequency       *string `json:"frequency"`
				StartTime       *string `json:"startTime"`
				StartWeekday    *int    `json:"startWeekday"`
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxSettingsBody)
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					return badRequest("body too large")
				}
				return badRequest("invalid body")
			}

			// The key is sealed before anything is written, so a plugin that cannot seal
			// refuses the whole change and the plain key lives only in this request.
			var keyCipher, keyNonce string
			if in.APIKey != nil {
				if strings.TrimSpace(*in.APIKey) == "" {
					return badRequest("apiKey must not be empty")
				}
				if box == nil {
					return errNoDreamingKey
				}
				var err error
				if keyCipher, keyNonce, err = box.Seal(*in.APIKey); err != nil {
					log.Printf("api: cannot seal the dreaming key: %v", err)
					return errors.New("cannot store the dreaming key")
				}
			}

			// apply is the one description of the change, run on a copy to validate it and
			// again inside the update's transaction on what that reads.
			apply := func(s *settings.Settings) {
				if in.MemoryAll != nil {
					s.MemoryAll = *in.MemoryAll
				}
				if in.Excluded != nil {
					s.Excluded = *in.Excluded
				}
				for _, id := range in.ExcludeAdd {
					if !setup.Contains(s.Excluded, id) {
						s.Excluded = append(s.Excluded, id)
					}
				}
				if len(in.ExcludeRemove) > 0 {
					s.Excluded = slices.DeleteFunc(s.Excluded, func(id string) bool {
						return setup.Contains(in.ExcludeRemove, id)
					})
				}
				if in.DreamingOn != nil {
					s.DreamingOn = *in.DreamingOn
				}
				if in.Provider != nil {
					s.Provider = strings.TrimSpace(*in.Provider)
				}
				if in.Model != nil {
					s.Model = strings.TrimSpace(*in.Model)
				}
				if in.CustomURL != nil {
					s.CustomURL = strings.TrimSpace(*in.CustomURL)
				}
				if in.MaxOutputTokens != nil {
					s.MaxOutputTokens = *in.MaxOutputTokens
				}
				if in.Frequency != nil {
					s.Frequency = *in.Frequency
				}
				if in.StartTime != nil {
					s.StartTime = *in.StartTime
				}
				if in.StartWeekday != nil {
					s.StartWeekday = *in.StartWeekday
				}
				if in.APIKey != nil {
					s.KeyCipher, s.KeyNonce = keyCipher, keyNonce
					s.KeyVersion++
				}
			}
			// check refuses a dreaming setting that cannot hold, naming the field.
			check := func(cur settings.Settings) error {
				next := cur
				next.Excluded = slices.Clone(cur.Excluded)
				apply(&next)
				// While the settings name no provider and dreamers are bound, the loop is
				// about to adopt the setting from those dreamers (#33); a provider set now
				// would race that adoption.
				if cur.Provider == "" && next.Provider != "" && binds != nil {
					all, err := binds.All(ctx)
					if err != nil {
						return err
					}
					if len(all) > 0 {
						return &answerError{status: http.StatusConflict, message: "dreaming settings are being adopted from existing dreamers; try again shortly"}
					}
				}
				// The stored key belongs to the provider it was given for.
				if cur.KeySet() && next.Provider != "" && next.Provider != cur.Provider && in.APIKey == nil {
					return badRequest("apiKey is required when the provider changes")
				}
				if cur.Provider != "" && next.Provider == "" && binds != nil {
					all, err := binds.All(ctx)
					if err != nil {
						return err
					}
					// With no provider and dreamers still bound, the loop would read the
					// dreamers' own settings back as the setting.
					if len(all) > 0 {
						return badRequest("provider cannot be cleared while dreamers exist")
					}
				}
				// The schedule is checked whenever it is sent, so a bad value is refused
				// now rather than stored and found when dreaming is turned on.
				if in.Frequency != nil || in.StartTime != nil || in.StartWeekday != nil {
					if err := settings.ValidateSchedule(next); err != nil {
						return badRequest(err.Error())
					}
				}
				if err := settings.ValidateMaxOutputTokens(next.MaxOutputTokens); err != nil {
					return badRequest(err.Error())
				}
				if !next.DreamingOn {
					return nil
				}
				turningOn := !cur.DreamingOn
				if (turningOn || in.APIKey != nil) && box == nil {
					return errNoDreamingKey
				}
				if err := settings.ValidateDreaming(next); err != nil {
					return badRequest(err.Error())
				}
				if !next.KeySet() {
					return badRequest("apiKey is required to turn dreaming on")
				}
				return nil
			}
			cur, err := memSettings.Get(ctx)
			if err != nil {
				return err
			}
			if err := check(cur); err != nil {
				return err
			}

			wasOn := false
			var before []string
			var prev settings.Settings
			v, err := memSettings.Update(ctx, caller.Sub, func(s *settings.Settings) {
				wasOn = s.MemoryAll
				before = slices.Clone(s.Excluded)
				prev = *s
				apply(s)
			})
			if err != nil {
				return err
			}
			// A pass is worth running now when the switch went on (agents to wire) or
			// the exclusions changed (an agent re-included is wired on that pass); a
			// dreaming change wants the loop to converge the dreamers at once.
			turnedOn := v.MemoryAll && !wasOn
			if (turnedOn || !slices.Equal(before, v.Excluded) || dreamingFieldsDiffer(prev, v)) && kick != nil {
				select {
				case kick <- struct{}{}:
				default: // a pass is already queued
				}
			}
			// Exclusions and Memory for all can change the dreamer bindings as
			// well as the dreaming fields, so every successful settings update
			// invalidates the status subscription.
			if dreaming != nil {
				dreaming.Driver.NotifyStatusChanged()
			}
			writeJSON(w, http.StatusOK, view(ctx, cred, v))
			return nil
		})
	})

	registerDreamingRoutes(mux, hub, binds, dreaming)

	// eligibility is computed on every read, as the admin, and stored nowhere: it
	// is a fact about the hub right now.
	mux.HandleFunc("GET /api/setup/eligibility", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if hub == nil {
				return errNoHub
			}
			v, err := memSettings.Get(ctx)
			if err != nil {
				return err
			}
			agents, _, err := hub.ListAgentsComplete(ctx, cred)
			if err != nil {
				return err
			}
			groups, err := hub.PluginGroups(ctx)
			if err != nil {
				return err
			}
			dreamerIDs := map[string]bool{}
			if binds != nil {
				all, err := binds.All(ctx)
				if err != nil {
					return err
				}
				for _, b := range all {
					dreamerIDs[b.Dreamer] = true
				}
			}
			// Images only for agents whose answer can depend on one; the rest are
			// decided by reasons that outrank the image's stamp. Each distinct image is
			// read once, and one that cannot be read — gone, or the hub failing on it —
			// is left out, so its agents read as not managed rather than failing the
			// whole list.
			images := map[string]setup.ImageState{}
			tried := map[string]bool{}
			for _, a := range agents {
				if !setup.NeedsImage(a, dreamerIDs, v.Excluded) || tried[a.ImageID] {
					continue
				}
				tried[a.ImageID] = true
				img, err := hub.GetImage(ctx, cred, a.ImageID)
				if err != nil {
					if !setup.IsNotFound(err) {
						log.Printf("api: eligibility: cannot read image %s, treating it as not managed: %v", a.ImageID, err)
					}
					continue
				}
				images[a.ImageID] = img
			}
			installs, err := store.List(ctx)
			if err != nil {
				return err
			}
			eligible, ineligible := setup.Eligibility(agents, images, dreamerIDs, groups, v.Excluded)
			if ineligible == nil {
				ineligible = []setup.Ineligible{}
			}
			wired := make(map[string]bool, len(installs))
			for _, in := range installs {
				wired[in.AgentID] = true
			}
			unwired := 0
			for _, a := range eligible {
				if !wired[a.ID] {
					unwired++
				}
			}
			writeJSON(w, http.StatusOK, struct {
				Ineligible      []setup.Ineligible `json:"ineligible"`
				EligibleUnwired int                `json:"eligibleUnwired"`
				Wired           int                `json:"wired"`
			}{ineligible, unwired, len(installs)})
			return nil
		})
	})
}

// agentNames names every agent the admin's listing shows; a hub that is not there or
// fails leaves the map empty and the callers say "unknown".
func agentNames(ctx context.Context, hub setup.Hub, cred string) map[string]string {
	names := map[string]string{}
	if hub == nil {
		return names
	}
	if agents, _, err := hub.ListAgentsComplete(ctx, cred); err == nil {
		for _, a := range agents {
			names[a.ID] = a.Name
		}
	}
	return names
}

type dreamingAgentView struct {
	AgentID  string            `json:"agentId"`
	Name     string            `json:"name"`
	State    string            `json:"state"`
	Position int               `json:"position"`
	Since    *time.Time        `json:"since"`
	LastRun  *dreammetrics.Run `json:"lastRun"`
}

// registerDreamingRoutes mounts run-now and the queue status, admin-only like the rest.
func registerDreamingRoutes(mux *http.ServeMux, hub setup.Hub, binds *dream.Store, d *Dreaming) {
	if d == nil || d.Driver == nil || d.Queue == nil {
		// Behind the gate like the live routes, so a caller who is not an admin is
		// refused the same way whether or not dreaming is available.
		unavailable := func(w http.ResponseWriter, r *http.Request) {
			setupGate(w, r, func(context.Context, string, *hubpkg.Caller) error {
				return &answerError{status: http.StatusServiceUnavailable, message: "dreaming unavailable"}
			})
		}
		mux.HandleFunc("POST /api/setup/dreaming/run", unavailable)
		mux.HandleFunc("GET /api/setup/dreaming/status", unavailable)
		mux.HandleFunc(dreamingStatusWSRoute, unavailable)
		mux.HandleFunc("GET /api/setup/dreaming/metrics", unavailable)
		return
	}

	mux.HandleFunc("GET /api/setup/dreaming/metrics", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			if d.Activity == nil {
				return &answerError{status: http.StatusServiceUnavailable, message: "dreaming unavailable"}
			}
			days := dreammetrics.DefaultDays
			if v := r.URL.Query().Get("days"); v != "" {
				if n, err := strconv.Atoi(v); err == nil {
					days = n
				}
			}
			bs, err := binds.All(ctx)
			if err != nil {
				return err
			}
			m, err := dreammetrics.Build(ctx, d.Activity, d.Queue, bs, agentNames(ctx, hub, cred), days, time.Now())
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, m)
			return nil
		})
	})

	mux.HandleFunc("POST /api/setup/dreaming/run", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			var in struct {
				AgentID string `json:"agentId"`
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxSettingsBody)
			// An empty body is "run all".
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
				return badRequest("invalid body")
			}
			var err error
			if in.AgentID != "" {
				err = d.Driver.RunNowOne(ctx, in.AgentID)
			} else {
				err = d.Driver.RunNowAll(ctx)
			}
			switch {
			case errors.Is(err, dreamqueue.ErrDreamingOff):
				return &answerError{status: http.StatusConflict, message: "dreaming is off"}
			case errors.Is(err, dreamqueue.ErrNoDreamer):
				return &answerError{status: http.StatusNotFound, message: "the agent has no dreamer"}
			case err != nil:
				return err
			}
			writeJSON(w, http.StatusAccepted, struct {
				Queued bool `json:"queued"`
			}{true})
			return nil
		})
	})

	mux.HandleFunc("GET /api/setup/dreaming/status", func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(ctx context.Context, cred string, caller *hubpkg.Caller) error {
			states, err := d.Driver.States(ctx)
			if err != nil {
				return err
			}
			round, err := d.Queue.CurrentRound(ctx)
			if err != nil {
				return err
			}
			next, err := d.Driver.NextRoundAt(ctx)
			if err != nil {
				return err
			}
			names := agentNames(ctx, hub, cred)
			agents := make([]dreamingAgentView, 0, len(states))
			for _, st := range states {
				name, ok := names[st.Target]
				if !ok {
					name = "unknown"
				}
				av := dreamingAgentView{AgentID: st.Target, Name: name, State: st.State, Position: st.Position, Since: st.Since}
				if st.LastRun != nil {
					av.LastRun = dreammetrics.RunView(*st.LastRun)
				}
				agents = append(agents, av)
			}
			var nextAt *time.Time
			if !next.IsZero() {
				nextAt = &next
			}
			writeJSON(w, http.StatusOK, struct {
				Agents       []dreamingAgentView       `json:"agents"`
				NextRoundAt  *time.Time                `json:"nextRoundAt"`
				CurrentRound *dreamqueue.RoundProgress `json:"currentRound"`
			}{agents, nextAt, round})
			return nil
		})
	})

	mux.HandleFunc(dreamingStatusWSRoute, func(w http.ResponseWriter, r *http.Request) {
		setupGate(w, r, func(context.Context, string, *hubpkg.Caller) error {
			serveDreamingStatusWS(w, r, d.Driver)
			return nil
		})
	})
}
