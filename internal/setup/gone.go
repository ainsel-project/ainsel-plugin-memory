package setup

import (
	"context"
	"errors"
	"fmt"
)

// The hub does not answer the plugin 404 for a resource that was deleted through its
// API. The plugin's credential is an ordinary principal, the read and write checks run
// before the handler looks the id up, and they are closed by default when no ownership
// row exists — and deleting an agent or a cron trigger deletes its ownership row. So
// after a delete, by the plugin or by a human in the console, every later GET or DELETE
// the plugin makes on that id answers 403. A 404 only comes back when the resource went
// some other way (kubectl) and its ownership row is still there.
//
// A 403 alone cannot be read as "gone", though: it is also what a missing permission or
// a revoked group says about a resource that is very much alive. So the rule every gone
// check here follows is:
//
//	GONE    iff the direct GET answers 404,
//	        or the direct GET/DELETE answers 403 AND the resource is absent from the
//	        plugin's own COMPLETE listing AND its group is one the plugin may act for;
//	PRESENT iff the direct GET answers 200;
//	UNKNOWN otherwise — an incomplete or refused listing, a group outside the plugin's,
//	        a 403 for a resource the listing still shows, any other status or transport
//	        error.
//
// UNKNOWN comes back as an error, and callers must leave state alone on it: teardown
// never happens on uncertainty. The group condition is what makes the listing's absence
// mean something — the plugin lists every resource in its groups, so absent from a
// complete listing of a group it holds is absent from the hub.

// AgentGone reports whether the agent is confirmed gone (true), present (false, nil), or
// cannot be told (an error). groupID is the group the agent was filed under, as the
// caller recorded it. cred is the plugin's background credential.
func AgentGone(ctx context.Context, hub Hub, cred, agentID, groupID string) (bool, error) {
	exists, err := hub.AgentExists(ctx, cred, agentID)
	if err == nil {
		return !exists, nil
	}
	return agentGoneAfter(ctx, hub, cred, agentID, groupID, err)
}

// TriggerGone is AgentGone for a cron trigger.
func TriggerGone(ctx context.Context, hub Hub, cred, triggerID, groupID string) (bool, error) {
	exists, err := hub.CronTriggerExists(ctx, cred, triggerID)
	if err == nil {
		return !exists, nil
	}
	return triggerGoneAfter(ctx, hub, cred, triggerID, groupID, err)
}

// deleteAgentConfirmed deletes an agent during a teardown or a rollback. Success and the
// hub's 404 (which HTTPHub already swallows) are done; a 403 is done only when the agent
// is confirmed gone by the listing; anything else is an error.
func deleteAgentConfirmed(ctx context.Context, hub Hub, cred, agentID, groupID string) error {
	err := hub.DeleteAgent(ctx, cred, agentID)
	if err == nil || IsNotFound(err) {
		return nil
	}
	if _, cerr := agentGoneAfter(ctx, hub, cred, agentID, groupID, err); cerr != nil {
		return cerr
	}
	return nil
}

// deleteTriggerConfirmed is deleteAgentConfirmed for a cron trigger.
func deleteTriggerConfirmed(ctx context.Context, hub Hub, cred, triggerID, groupID string) error {
	err := hub.DeleteCronTrigger(ctx, cred, triggerID)
	if err == nil || IsNotFound(err) {
		return nil
	}
	if _, cerr := triggerGoneAfter(ctx, hub, cred, triggerID, groupID, err); cerr != nil {
		return cerr
	}
	return nil
}

// agentGoneAfter decides a direct call's failure: true on a 404, true on a 403 the
// listing confirms, an error (the original one, joined with why it stayed unknown)
// otherwise. It never answers (false, nil).
func agentGoneAfter(ctx context.Context, hub Hub, cred, agentID, groupID string, direct error) (bool, error) {
	if IsNotFound(direct) {
		return true, nil
	}
	if RefusalStatus(direct) != 403 {
		return false, direct
	}
	return absentFromListing(ctx, hub, groupID, direct, "agent "+agentID, func() (bool, bool, error) {
		agents, complete, err := hub.ListAgentsComplete(ctx, cred)
		for _, a := range agents {
			if a.ID == agentID {
				return true, complete, err
			}
		}
		return false, complete, err
	})
}

func triggerGoneAfter(ctx context.Context, hub Hub, cred, triggerID, groupID string, direct error) (bool, error) {
	if IsNotFound(direct) {
		return true, nil
	}
	if RefusalStatus(direct) != 403 {
		return false, direct
	}
	return absentFromListing(ctx, hub, groupID, direct, "cron trigger "+triggerID, func() (bool, bool, error) {
		ids, complete, err := hub.ListCronTriggers(ctx, cred)
		return Contains(ids, triggerID), complete, err
	})
}

// absentFromListing is the 403 half of the rule: the group must be the plugin's, the
// listing complete, and the resource not in it.
func absentFromListing(ctx context.Context, hub Hub, groupID string, direct error, what string,
	list func() (listed, complete bool, err error)) (bool, error) {

	groups, err := hub.PluginGroups(ctx)
	if err != nil {
		return false, errors.Join(direct, err)
	}
	if groupID == "" || !Contains(groups, groupID) {
		return false, fmt.Errorf("setup: the hub refused %s and the plugin may not act for its group %q, so it cannot tell whether it is gone: %w", what, groupID, direct)
	}
	listed, complete, err := list()
	switch {
	case err != nil:
		return false, errors.Join(direct, err)
	case listed:
		return false, fmt.Errorf("setup: the hub refused %s but still lists it: %w", what, direct)
	case !complete:
		return false, fmt.Errorf("setup: the hub refused %s and its listing was incomplete, so it cannot tell whether it is gone: %w", what, direct)
	}
	return true, nil
}
