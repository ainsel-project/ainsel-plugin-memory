package setup

import (
	"context"
	"fmt"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
)

// DreamPrompt is the cron trigger's fixed line; the target comes from the binding.
const DreamPrompt = "Dream now. Follow the memory-dreaming skill."

// DreamTriggerName is the cron trigger's name for a target.
func DreamTriggerName(targetID string) string { return "dream-" + targetID }

// DisableDreaming turns dreaming off for one target, marking first and tearing down
// after. It marks the binding "disabling" (the dream tools refuse from that moment),
// deletes the trigger and clears its id off the row, then deletes the dreamer agent —
// all with the plugin's background credential — and only then removes the row.
//
// A resource counts as deleted when the delete succeeds or the resource is confirmed
// gone (AgentGone's rule: a 404, or a 403 for something absent from the plugin's
// complete listing of a group it holds). The cleared trigger id is the teardown's own
// progress note: the hub answers a second delete of a trigger the plugin already removed
// with a 403, so a resumed teardown must not ask again. On any failure the marked row
// stays, and calling DisableDreaming again resumes from it. A target with no binding is
// a no-op.
func DisableDreaming(ctx context.Context, hub Hub, binds *dream.Store, targetID string) error {
	all, err := binds.All(ctx)
	if err != nil {
		return err
	}
	var row dream.Binding
	found := false
	for _, b := range all {
		if b.Target == targetID {
			row, found = b, true
			break
		}
	}
	if !found {
		return nil
	}
	bg, err := hub.BackgroundCredential(ctx)
	if err != nil {
		return err
	}
	if err := binds.SetStatus(ctx, row.Dreamer, time.Now(), dream.DisablingDrift); err != nil {
		return err
	}
	if row.TriggerID != "" {
		if err := deleteTriggerConfirmed(ctx, hub, bg, row.TriggerID, row.GroupID); err != nil {
			return fmt.Errorf("deleting the dreaming trigger: %w", err)
		}
		if err := binds.ClearTrigger(ctx, row.Dreamer); err != nil {
			return err
		}
	}
	if err := deleteAgentConfirmed(ctx, hub, bg, row.Dreamer, row.GroupID); err != nil {
		return fmt.Errorf("deleting the dreamer agent: %w", err)
	}
	return binds.Unbind(ctx, row.Dreamer)
}
