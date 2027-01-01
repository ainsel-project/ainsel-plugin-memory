package setup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strconv"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/content"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
)

// PlaceholderSchedule is the schedule every dreamer trigger is created with. The trigger
// is created disabled and stays so; only the queue driver enables it, for one minute, on
// a schedule of its own. The placeholder (midnight on 1 January) is never what wakes a
// dreamer.
const PlaceholderSchedule = "0 0 1 1 *"

// DreamOutcome is what one Converge pass did for one target: "created", "updated",
// "removed", "blocked" or "failed". Message never carries the key or a request body.
type DreamOutcome struct {
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// noKeyMessage is the blocked outcome of a target Converge cannot make a dreamer for.
const noKeyMessage = "enter the key to cover new agents"

// refusedHint is what a 403 on a dreamer create means the admin has to do.
const refusedHint = "the hub refused — approve the plugin's agents:write / triggers:write permissions and give it writer group access"

// LLMFingerprint is the provider|model|url a dreamer made from the settings runs on, as
// a binding records it (dream.Binding.LLM). An output limit is appended only when one is
// set, so bindings recorded before the setting existed still match.
func LLMFingerprint(s settings.Settings) string {
	fp := fingerprint(s.Provider, s.Model, s.CustomURL)
	if s.MaxOutputTokens > 0 {
		fp += "|" + strconv.Itoa(s.MaxOutputTokens)
	}
	return fp
}

func fingerprint(provider, model, customURL string) string {
	return provider + "|" + model + "|" + customURL
}

// Converge brings the dreamers in line with the one dreaming setting, on the plugin's
// background credential throughout. The targets it wants are the eligible agents
// (Eligibility, over agents, images and groups) that have an install row, and only while
// s.DreamingOn is set. Per binding, in order:
//
//   - its group is not one the plugin may act for: skipped, never torn down;
//   - marked disabling: the teardown is resumed (DisableDreaming), nothing else written;
//   - dreaming off, or the target listed but no longer wanted (ineligible, excluded,
//     unwired): torn down through DisableDreaming;
//   - the target absent from agents: torn down only when AgentGone confirms it; present
//     but unlisted, it is kept as it is;
//   - the dreamer confirmed gone: the binding is torn down and the target made again
//     below, like any target without a dreamer;
//   - otherwise kept: a gone trigger is re-created (disabled, PlaceholderSchedule), a
//     binding from per-agent dreaming (#33, no LLM fingerprint) has its enabled nightly
//     trigger disabled once, a missing dreaming skill is granted again, and a dreamer
//     whose model or key is older than the settings is updated in place.
//
// Before any create, dreamers no binding names are deleted (removeStrays), and a group
// that had one gets no new dreamer this pass. Each wanted target without a dreamer then
// gets one: the agent (its own image, the
// dreamer persona and skill, no enabledTools), a disabled trigger, and the binding with
// the settings' key version and fingerprint, rolled back on a failure. The target is
// wired already, so no image is written. With no key (or no Box) creation is "blocked";
// teardown never needs the key.
//
// A binding whose checks or writes fail keeps the status the last pass left on it: a pass
// that could not look did not look. One target's failure never stops the others.
func Converge(ctx context.Context, hub Hub, binds *dream.Store, store *Store, box *secret.Box, s settings.Settings,
	agents []AgentState, images map[string]ImageState, groups []string) []DreamOutcome {

	bg, err := hub.BackgroundCredential(ctx)
	if err != nil {
		return []DreamOutcome{{Status: "failed", Message: "no background credential: " + err.Error()}}
	}
	bindings, err := binds.All(ctx)
	if err != nil {
		return []DreamOutcome{{Status: "failed", Message: "reading the dreamer bindings: " + err.Error()}}
	}
	installs, err := store.List(ctx)
	if err != nil {
		return []DreamOutcome{{Status: "failed", Message: "reading the installs: " + err.Error()}}
	}

	wired := make(map[string]bool, len(installs))
	for _, in := range installs {
		wired[in.AgentID] = true
	}
	dreamerIDs := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		dreamerIDs[b.Dreamer] = true
	}
	byID := make(map[string]AgentState, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}
	eligible, _ := Eligibility(agents, images, dreamerIDs, groups, s.Excluded)
	wanted := map[string]bool{}
	if s.DreamingOn {
		for _, a := range eligible {
			if wired[a.ID] {
				wanted[a.ID] = true
			}
		}
	}

	c := &converger{hub: hub, binds: binds, box: box, s: s, fp: LLMFingerprint(s), bg: bg, groups: groups, byID: byID, wanted: wanted}
	out, cleaning := c.removeStrays(ctx, agents, dreamerIDs)
	covered := map[string]bool{}
	for _, b := range bindings {
		o, stands := c.binding(ctx, b)
		if o.Status != "" {
			out = append(out, o)
		}
		if stands {
			covered[b.Target] = true
		}
	}
	for _, a := range eligible {
		if !wanted[a.ID] || covered[a.ID] {
			continue
		}
		if cleaning[a.GroupID] {
			out = append(out, DreamOutcome{AgentID: a.ID, Status: "blocked", Message: "cleaning up a previous dreamer first"})
			continue
		}
		out = append(out, c.create(ctx, a))
	}
	return out
}

// removeStrays deletes the plugin's dreamers that no binding names: one whose create
// answered an error after the hub had made it, or whose rollback delete failed. Left
// alone, each such failure would leave a dreamer behind and the next pass would make
// another. A stray is recognised by the marker (IsDreamer with no binding ids: this
// plugin's stamp and the dreaming skill) and deleted with the background credential under
// the gone rules. A group that had a stray, deleted or not, gets no new dreamer this pass,
// so a create can never race the cleanup of the one before it. A stray in a group the
// plugin may not act for is left alone.
func (c *converger) removeStrays(ctx context.Context, agents []AgentState, dreamerIDs map[string]bool) ([]DreamOutcome, map[string]bool) {
	var out []DreamOutcome
	cleaning := map[string]bool{}
	for _, a := range agents {
		if dreamerIDs[a.ID] || !IsDreamer(a, nil) || !Contains(c.groups, a.GroupID) {
			continue
		}
		cleaning[a.GroupID] = true
		if err := deleteAgentConfirmed(ctx, c.hub, c.bg, a.ID, a.GroupID); err != nil {
			out = append(out, failed(a.ID, "deleting a dreamer no binding names: "+err.Error()))
			continue
		}
		log.Printf("setup: deleted dreamer %s (%s): no binding names it", a.ID, a.Name)
		out = append(out, DreamOutcome{AgentID: a.ID, Status: "removed", Message: "a dreamer no binding named"})
	}
	return out, cleaning
}

// converger is one Converge pass: what it read once, and the key it opens at most once.
type converger struct {
	hub    Hub
	binds  *dream.Store
	box    *secret.Box
	s      settings.Settings
	fp, bg string
	groups []string
	byID   map[string]AgentState
	wanted map[string]bool

	keyRead     bool
	key, keyErr string
}

// openKey is the settings' key, opened once per pass. ok false with an empty msg means
// there is no key (none stored, or no Box to open it); a msg means it would not open.
func (c *converger) openKey() (key string, ok bool, msg string) {
	if !c.keyRead {
		c.keyRead = true
		if c.box != nil && c.s.KeySet() {
			k, err := c.box.Open(c.s.KeyCipher, c.s.KeyNonce)
			if err != nil {
				c.keyErr = "the stored key cannot be read; enter it again"
			} else {
				c.key = k
			}
		}
	}
	return c.key, c.key != "", c.keyErr
}

func failed(target, msg string) DreamOutcome {
	return DreamOutcome{AgentID: target, Status: "failed", Message: msg}
}

// binding converges one binding. stands is whether a binding for the target is still
// there afterwards, so the create step leaves the target alone.
func (c *converger) binding(ctx context.Context, b dream.Binding) (o DreamOutcome, stands bool) {
	if !Contains(c.groups, b.GroupID) {
		// Access revoked after the dreamer was made: nothing is written for this group,
		// teardown included.
		log.Printf("setup: skipping dreamer %s: the plugin may not act for group %s", b.Dreamer, b.GroupID)
		return DreamOutcome{}, true
	}
	if b.Drift == dream.DisablingDrift || !c.s.DreamingOn {
		return c.teardown(ctx, b)
	}
	if _, listed := c.byID[b.Target]; listed {
		if !c.wanted[b.Target] {
			return c.teardown(ctx, b)
		}
	} else {
		// Absent from the list is not proof of gone: the list may be narrowed or cut
		// short, and teardown cannot be undone. AgentGone confirms it the way the hub can
		// answer the plugin; anything less leaves the binding as the last pass left it.
		gone, err := AgentGone(ctx, c.hub, c.bg, b.Target, b.GroupID)
		if err != nil {
			return failed(b.Target, "cannot tell whether the agent is gone: "+err.Error()), true
		}
		if gone {
			return c.teardown(ctx, b)
		}
	}
	return c.keep(ctx, b)
}

// teardown turns dreaming off for the binding's target, mark then delete.
func (c *converger) teardown(ctx context.Context, b dream.Binding) (DreamOutcome, bool) {
	if err := DisableDreaming(ctx, c.hub, c.binds, b.Target); err != nil {
		return failed(b.Target, "turning dreaming off: "+err.Error()), true
	}
	return DreamOutcome{AgentID: b.Target, Status: "removed"}, false
}

// keep maintains a binding that stays: its dreamer, trigger, skill and model.
func (c *converger) keep(ctx context.Context, b dream.Binding) (DreamOutcome, bool) {
	dreamer, listed := c.byID[b.Dreamer]
	if !listed {
		gone, err := AgentGone(ctx, c.hub, c.bg, b.Dreamer, b.GroupID)
		if err != nil {
			return failed(b.Target, "cannot tell whether the dreamer is gone: "+err.Error()), true
		}
		if gone {
			if err := DisableDreaming(ctx, c.hub, c.binds, b.Target); err != nil {
				return failed(b.Target, "removing the binding of the missing dreamer: "+err.Error()), true
			}
			return DreamOutcome{AgentID: b.Target, Status: "removed", Message: "the dreamer " + b.Dreamer + " was gone"}, false
		}
		// Present but unlisted: its skills cannot be read, so the grant is not checked.
		dreamer = AgentState{ID: b.Dreamer, Skills: []string{DreamSkillName}}
	}

	var corrections []string
	triggerGone := true
	if b.TriggerID != "" {
		var err error
		if triggerGone, err = TriggerGone(ctx, c.hub, c.bg, b.TriggerID, b.GroupID); err != nil {
			return failed(b.Target, "cannot tell whether the trigger is gone: "+err.Error()), true
		}
	}
	if triggerGone {
		id, err := c.hub.CreateCronTrigger(ctx, c.bg, dreamTrigger(b.Target, b.GroupID, b.Dreamer))
		if err != nil {
			return failed(b.Target, "re-creating the dream trigger: "+err.Error()), true
		}
		if err := c.binds.SetTrigger(ctx, b.Dreamer, id); err != nil {
			// The row would not take the id — a disable marked it after this pass read
			// it, or it is gone. The trigger must not outlive that: nothing would ever
			// delete it. Best effort; a failure is logged with the id for a human.
			if derr := c.hub.DeleteCronTrigger(ctx, c.bg, id); derr != nil {
				slog.Warn("setup: dream trigger created but neither recorded nor deleted; remove it by hand",
					"dreamer", b.Dreamer, "trigger", id, "error", err, "deleteError", derr)
			}
			return failed(b.Target, "recording the re-created trigger: "+err.Error()), true
		}
		b.TriggerID = id
		corrections = append(corrections, "re-created the dream trigger")
	}

	if b.LLM == "" {
		// A binding from per-agent dreaming (#33): its trigger was made enabled on a
		// nightly schedule, and nothing but the queue may wake a dreamer now. The PUT is
		// made once — recording the dreamer's model, read from the hub, is what marks the
		// binding as converted — and repeated harmlessly if that record fails.
		if !triggerGone {
			off := false
			if err := c.hub.UpdateCronTrigger(ctx, c.bg, b.TriggerID, CronTriggerUpdate{Enabled: &off}); err != nil {
				return failed(b.Target, "disabling the old nightly trigger: "+err.Error()), true
			}
			corrections = append(corrections, "disabled the old nightly trigger")
		}
		llm, err := c.hub.GetAgentLLM(ctx, c.bg, b.Dreamer)
		if err != nil {
			return failed(b.Target, "reading the dreamer's model: "+err.Error()), true
		}
		b.LLM = fingerprint(llm.Provider, llm.Model, llm.CustomURL)
		if err := c.binds.SetLLM(ctx, b.Dreamer, b.KeyVersion, b.LLM); err != nil {
			return failed(b.Target, "recording the dreamer's model: "+err.Error()), true
		}
	}

	if !Contains(dreamer.Skills, DreamSkillName) {
		if err := c.hub.AssignSkill(ctx, c.bg, DreamSkillName, b.Dreamer); err != nil {
			return failed(b.Target, "granting the dreaming skill: "+err.Error()), true
		}
		corrections = append(corrections, "re-granted the dreaming skill")
	}
	if err := c.binds.SetStatus(ctx, b.Dreamer, time.Now(), JoinDrift(corrections)); err != nil {
		return failed(b.Target, "recording the dreamer's status: "+err.Error()), true
	}
	return c.refresh(ctx, b), true
}

// refresh updates a dreamer whose model or key is older than the settings, in place.
// Without a key there is nothing to write it with, and the dreamer is left as it is.
func (c *converger) refresh(ctx context.Context, b dream.Binding) DreamOutcome {
	if b.LLM == c.fp && b.KeyVersion >= c.s.KeyVersion {
		return DreamOutcome{}
	}
	key, ok, msg := c.openKey()
	if !ok {
		if msg != "" {
			return failed(b.Target, msg)
		}
		return DreamOutcome{}
	}
	if err := c.hub.UpdateDreamerLLM(ctx, c.bg, b.Dreamer, DreamerAgent{
		Provider: c.s.Provider, Model: c.s.Model, CustomURL: c.s.CustomURL, APIKey: key,
		MaxOutputTokens: c.s.MaxOutputTokens,
	}); err != nil {
		return failed(b.Target, "updating the dreamer's model: "+describeCreateFailure(err))
	}
	if err := c.binds.SetLLM(ctx, b.Dreamer, c.s.KeyVersion, c.fp); err != nil {
		return failed(b.Target, "recording the dreamer's model: "+err.Error())
	}
	return DreamOutcome{AgentID: b.Target, Status: "updated", Message: "dreamer " + b.Dreamer + " runs " + c.s.Model}
}

// create makes a dreamer, its disabled trigger and the binding for one target, in that
// order, rolling back on a failure so nothing is left half-made.
//
// No EnabledTools grant: the hub's catalog refresh cannot list this plugin's
// token-protected MCP server, and the hub's agent create rejects (400 "enabledTools not
// in image") any tool missing from the image catalog. With the field empty the hub applies
// no restriction, and the dream tools ride on the MCP row; the plugin itself answers them
// for bound dreamers only. Follow ainsel #368.
func (c *converger) create(ctx context.Context, target AgentState) DreamOutcome {
	key, ok, msg := c.openKey()
	if !ok {
		if msg != "" {
			return failed(target.ID, msg)
		}
		return DreamOutcome{AgentID: target.ID, Status: "blocked", Message: noKeyMessage}
	}
	dreamerID, err := c.hub.CreateAgent(ctx, c.bg, DreamerAgent{
		Name:            "dreamer-" + target.ID,
		DisplayName:     "Dreamer for " + target.Name,
		GroupID:         target.GroupID,
		ImageID:         target.ImageID,
		PersonaText:     content.DreamerPersona(),
		Provider:        c.s.Provider,
		Model:           c.s.Model,
		Skills:          []string{DreamSkillName},
		APIKey:          key,
		CustomURL:       c.s.CustomURL,
		MaxOutputTokens: c.s.MaxOutputTokens,
	})
	if err != nil {
		return failed(target.ID, "creating the dreamer agent: "+describeCreateFailure(err))
	}
	triggerID, err := c.hub.CreateCronTrigger(ctx, c.bg, dreamTrigger(target.ID, target.GroupID, dreamerID))
	if err != nil {
		msg := "creating the dreaming trigger: " + describeCreateFailure(err)
		if rollback := deleteAgentConfirmed(ctx, c.hub, c.bg, dreamerID, target.GroupID); rollback != nil {
			msg += "; rolling back the dreamer: " + rollback.Error()
		}
		return failed(target.ID, msg)
	}
	if err := c.binds.Bind(ctx, dream.Binding{
		Dreamer: dreamerID, Target: target.ID, GroupID: target.GroupID, ImageID: target.ImageID, TriggerID: triggerID,
		KeyVersion: c.s.KeyVersion, LLM: c.fp,
	}); err != nil {
		rollback := errors.Join(
			deleteTriggerConfirmed(ctx, c.hub, c.bg, triggerID, target.GroupID),
			deleteAgentConfirmed(ctx, c.hub, c.bg, dreamerID, target.GroupID))
		return failed(target.ID, "recording the binding: "+errors.Join(err, rollback).Error())
	}
	return DreamOutcome{AgentID: target.ID, Status: "created", Message: "dreamer " + dreamerID}
}

// dreamTrigger is a dreamer's trigger: disabled, on the placeholder schedule.
func dreamTrigger(targetID, groupID, dreamerID string) CronTrigger {
	return CronTrigger{
		Name:     DreamTriggerName(targetID),
		GroupID:  groupID,
		AgentRef: dreamerID,
		Schedule: PlaceholderSchedule,
		Prompt:   DreamPrompt,
		Enabled:  false,
	}
}

// describeCreateFailure is a hub write error as the outcome shows it: a 403 names the
// fix, anything else is the error itself (which never carries a request body).
func describeCreateFailure(err error) string {
	if RefusalStatus(err) == 403 {
		return refusedHint + " (" + err.Error() + ")"
	}
	return err.Error()
}

// AdoptBindings carries per-agent dreaming (#33) over to the one setting. When the
// settings name no provider and a binding exists (one not being torn down), it turns
// dreaming on with the provider, model and URL of the first such dreamer the hub can
// read, oldest first. The key stays unset: #33 never stored one, so new targets wait for
// the admin to enter it, while the adopted dreamers keep the key the hub already holds.
// It never tears anything down, and settings that name a provider are left alone.
//
// main runs it once before the loop starts; the loop runs it again while the settings
// are still unadopted, so a hub that was not ready at start does not leave the bindings
// read as "dreaming off".
func AdoptBindings(ctx context.Context, hub Hub, binds *dream.Store, store *settings.Store) error {
	cur, err := store.Get(ctx)
	if err != nil {
		return err
	}
	if cur.Provider != "" {
		return nil
	}
	all, err := binds.All(ctx)
	if err != nil {
		return err
	}
	var live []dream.Binding
	for _, b := range all {
		if b.Drift != dream.DisablingDrift {
			live = append(live, b)
		}
	}
	if len(live) == 0 {
		return nil
	}
	bg, err := hub.BackgroundCredential(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range live {
		llm, err := hub.GetAgentLLM(ctx, bg, b.Dreamer)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if llm.Provider == "" || llm.Model == "" {
			errs = append(errs, fmt.Errorf("setup: dreamer %s names no model", b.Dreamer))
			continue
		}
		_, err = store.Update(ctx, ManagedBy, func(s *settings.Settings) {
			if s.Provider != "" {
				return // set by someone else since the read
			}
			s.DreamingOn = true
			s.Provider, s.Model, s.CustomURL = llm.Provider, llm.Model, ""
			if llm.Provider == "custom" {
				s.CustomURL = llm.CustomURL
			}
		})
		if err == nil {
			log.Printf("setup: adopted per-agent dreaming: dreaming on with %s %s; enter the key to cover new agents", llm.Provider, llm.Model)
		}
		return err
	}
	return fmt.Errorf("setup: cannot read any dreamer's model to adopt: %w", errors.Join(errs...))
}
