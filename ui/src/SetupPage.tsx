import {
  Button,
  Notice,
  Panel,
  RegisterTable,
  Tag,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useEffect, useState } from 'react';
import {
  applySetup,
  failureMessage,
  formatInstant,
  getDreamingStatus,
  getEligibility,
  getSettings,
  getSetupOptions,
  planSetup,
  putSettings,
  removeSetup,
  repairSetup,
} from './api';
import type {
  EligibilityResponse,
  Ineligible,
  MemorySettings,
  SetupAgentOption,
  SetupApplyResponse,
  SetupInstall,
  SetupOp,
  SetupOptionsResponse,
  SetupPlanResponse,
  SettingsPatch,
} from './api';

// SetupPage fills the manifest's page "/setup", which the console mounts at
// /p/memory/setup — and the manifest marks it `visibility: admin`, so the console
// only ever shows it to a site administrator. The backend does not trust that:
// every route under /api/setup/ re-checks the caller, and this page is the
// comfortable path, not the permission.
//
// The wizard is three moments on one screen. A picker of the agents the caller can
// read that sit in a group the plugin may act for — the options route pre-filters to
// those, since an agent outside them is one the plan must block — each saying
// whether a wiring already exists. A preview — the same plan the
// apply will re-derive before it writes a single thing, which is why what is shown
// is what gets done. And the installs table, where every wiring this plugin made can
// be repaired (the re-apply, by hand) or removed (taking back exactly what the
// wiring added — never a row a hand-wiring or another agent put on the image).
//
// Everything reads and writes through `usePluginContext().api`, and every failure
// lands as a Notice rather than a throw: a throw takes the whole page into the
// console's error boundary, and an operator mid-outage needs the rest of it up. The
// phrase the backend answered with is what the Notice says — it names the fault
// ("hub unavailable", the block's own sentence) better than this page can guess.
export function SetupPage() {
  const { api, user } = usePluginContext();
  // The settings routes are admin-only on the backend; the page hides the switch and
  // does not even ask for them when the caller is not an admin.
  const isAdmin = user.isAdmin;

  // The picker, the plugin's group access, and the installs table all arrive in one
  // read, because they are one picture: which agents exist, which groups the plugin
  // may act for, and which are already wired. `tick` re-runs the read after anything
  // that changed the table.
  const [options, setOptions] = useState<SetupOptionsResponse | null>(null);
  const [optionsError, setOptionsError] = useState<string | null>(null);
  const [tick, setTick] = useState(0);

  // The basket: agents picked for a preview. An array rather than a set because
  // React state wants a fresh value per change, and the order is the pick order.
  const [selected, setSelected] = useState<string[]>([]);

  // The preview and the apply's answer. The plan is kept until it is applied or
  // discarded, so the operator reads the ops and then acts on exactly them.
  const [plan, setPlan] = useState<SetupPlanResponse | null>(null);
  const [planError, setPlanError] = useState<string | null>(null);
  const [applied, setApplied] = useState<SetupApplyResponse | null>(null);
  const [applyError, setApplyError] = useState<string | null>(null);

  // One flag for every action that writes — preview included, because a preview
  // while another action is in flight reads a state that is on its way out.
  const [busy, setBusy] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    getSetupOptions(api)
      .then((response) => {
        if (!cancelled) {
          setOptions(response);
          setOptionsError(null);
        }
      })
      .catch((error: unknown) => {
        if (!cancelled)
          setOptionsError(
            failureMessage(error, 'Could not load the setup state'),
          );
      });
    return () => {
      cancelled = true;
    };
  }, [api, tick]);

  // The switch, the exclusions and who is left out, from the two admin-only routes. Each
  // read stands alone: a failed eligibility read must not take the switch and the
  // exclusions with it, and a failed settings read leaves nothing to exclude against.
  const [settings, setSettings] = useState<MemorySettings | null>(null);
  const [settingsError, setSettingsError] = useState<string | null>(null);
  const [eligibility, setEligibility] = useState<EligibilityResponse | null>(
    null,
  );
  const [eligibilityError, setEligibilityError] = useState<string | null>(null);
  // The agents that have a dreamer, from the dreaming status (it lists every bound
  // target). Only the Remove confirm reads it, so a failed read is silent: the confirm
  // then leaves the dreamer sentence out.
  const [dreamers, setDreamers] = useState<string[]>([]);

  useEffect(() => {
    if (!isAdmin) return;
    let cancelled = false;
    getSettings(api)
      .then((next) => {
        if (!cancelled) {
          setSettings(next);
          setSettingsError(null);
        }
      })
      .catch((error: unknown) => {
        if (!cancelled) {
          setSettings(null);
          setSettingsError(
            failureMessage(error, 'Could not load the memory-for-all settings'),
          );
        }
      });
    getEligibility(api)
      .then((next) => {
        if (!cancelled) {
          setEligibility(next);
          setEligibilityError(null);
        }
      })
      .catch((error: unknown) => {
        if (!cancelled) {
          setEligibility(null);
          setEligibilityError(
            failureMessage(error, 'Could not load who is not getting memory'),
          );
        }
      });
    getDreamingStatus(api)
      .then((next) => {
        if (!cancelled) setDreamers(next.agents.map((agent) => agent.agentId));
      })
      .catch(() => {
        if (!cancelled) setDreamers([]);
      });
    return () => {
      cancelled = true;
    };
  }, [api, tick, isAdmin]);

  const reload = () => setTick((n) => n + 1);

  // One write for the switch and the exclusions; the page re-reads everything after,
  // success or not, because a refused write leaves a state worth showing.
  const saveSettings = async (patch: SettingsPatch, fallback: string) => {
    setBusy(true);
    setActionError(null);
    try {
      await putSettings(api, patch);
    } catch (error: unknown) {
      setActionError(failureMessage(error, fallback));
    } finally {
      reload();
      setBusy(false);
    }
  };

  // Exclusions go as deltas the server applies to the stored list, never as a whole list
  // rebuilt here: this page's copy may be stale, and a full list from it would drop
  // exclusions someone else made since. The actions only exist once settings have loaded.
  const excludedIds = (settings?.excluded ?? []).map((entry) => entry.agentId);
  const canExclude = isAdmin && settings !== null;

  const exclude = (agentId: string, name: string) => {
    if (
      !window.confirm(
        `Exclude ${name}? It keeps its wiring, but the plugin refuses its memory calls from now on.`,
      )
    ) {
      return;
    }
    void saveSettings({ excludeAdd: [agentId] }, 'Excluding failed');
  };

  const includeAgain = (agentId: string) =>
    saveSettings({ excludeRemove: [agentId] }, 'Including again failed');

  const toggle = (agentId: string) => {
    // The basket is edited, not re-picked: a preview already on screen stays about
    // the old basket until the operator previews again, and changing one checkbox
    // must not silently answer about a different set than the one shown.
    setSelected((current) =>
      current.includes(agentId)
        ? current.filter((id) => id !== agentId)
        : [...current, agentId],
    );
  };

  const preview = async () => {
    setBusy(true);
    setPlanError(null);
    setApplied(null);
    try {
      setPlan(await planSetup(api, selected));
    } catch (error: unknown) {
      setPlan(null);
      setPlanError(failureMessage(error, 'Could not build the preview'));
    } finally {
      setBusy(false);
    }
  };

  const apply = async () => {
    setBusy(true);
    setApplyError(null);
    try {
      const response = await applySetup(api, selected);
      setApplied(response);
      setPlan(null);
      setSelected([]);
      reload();
    } catch (error: unknown) {
      // A refused apply leaves the preview up: the block is the answer, and it is
      // the same words the preview would show.
      setApplyError(failureMessage(error, 'The apply was refused'));
      reload();
    } finally {
      setBusy(false);
    }
  };

  const repair = async (agentId: string) => {
    setBusy(true);
    setActionError(null);
    try {
      await repairSetup(api, agentId);
      reload();
    } catch (error: unknown) {
      setActionError(failureMessage(error, 'The repair failed'));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (agentId: string, name: string) => {
    // With the switch on, the backend also excludes the agent — otherwise the loop would
    // wire it straight back — and a remove takes the agent's dreamer down with the wiring
    // (Plan 5), so the operator is told before, not after. With neither, nothing is asked.
    const dreams = dreamers.includes(agentId);
    if (settings?.memoryAll || dreams) {
      const question = settings?.memoryAll
        ? `Remove ${name}? Memory for all agents is on, so ${name} is also excluded — otherwise it would be wired again within minutes.`
        : `Remove ${name}?`;
      if (
        !window.confirm(
          dreams ? `${question} Its dreamer is removed too.` : question,
        )
      ) {
        return;
      }
    }
    setBusy(true);
    setActionError(null);
    try {
      await removeSetup(api, agentId);
      reload();
    } catch (error: unknown) {
      setActionError(failureMessage(error, 'The remove failed'));
    } finally {
      setBusy(false);
    }
  };

  const blocked = plan !== null && (plan.verdict.blocking?.length ?? 0) > 0;
  const ops = plan?.ops ?? [];
  const installed = options?.installs ?? [];

  return (
    <div className="memory-setup-page stack gap-lg">
      {optionsError !== null && <Notice variant="err">{optionsError}</Notice>}
      {actionError !== null && <Notice variant="err">{actionError}</Notice>}
      {options !== null && options.pluginGroups.length === 0 && (
        <Notice variant="warn">
          The plugin may not act for any group, so nothing can be wired
          (currently acting for {options.pluginGroups.length} groups). Grant
          groups under Plugins → Memory → Group Access.
        </Notice>
      )}

      {isAdmin && settingsError !== null && (
        <Notice variant="err">{settingsError}</Notice>
      )}
      {isAdmin && settings !== null && (
        <Panel title="Memory for all agents" className="memory-setup-all">
          <label>
            <input
              type="checkbox"
              role="switch"
              checked={settings.memoryAll}
              disabled={busy}
              onChange={() =>
                saveSettings(
                  { memoryAll: !settings.memoryAll },
                  'Saving the switch failed',
                )
              }
            />{' '}
            Memory for all agents
          </label>
          <p className="memory-setup-status text-muted">
            Every agent the plugin can reach gets memory, including new ones.
            Turning this off stops adding agents; it removes nothing.
          </p>
          {eligibilityError !== null && (
            <Notice variant="err">{eligibilityError}</Notice>
          )}
          {eligibility !== null && (
            <details className="memory-setup-ineligible">
              <summary>
                Not getting memory ({eligibility.ineligible.length})
              </summary>
              <RegisterTable
                rows={eligibility.ineligible}
                columns={ineligibleColumns(busy, includeAgain)}
                rowKey={(row: Ineligible) => row.agentId}
                emptyLabel="Every reachable agent gets memory."
              />
            </details>
          )}
        </Panel>
      )}

      <Panel title="Agents" className="memory-setup-agents">
        <RegisterTable
          rows={options?.agents ?? []}
          columns={agentColumns(
            busy,
            selected,
            toggle,
            canExclude ? excludedIds : null,
            exclude,
          )}
          rowKey={(agent: SetupAgentOption) => agent.id}
          emptyLabel={
            options === null
              ? 'Loading…'
              : options.pluginGroups.length === 0
                ? 'The plugin may not act for any group.'
                : 'No agents in a group the plugin may act for.'
          }
        />
        <div className="memory-setup-controls cluster">
          <Button
            variant="primary"
            disabled={busy || selected.length === 0}
            onClick={preview}
          >
            Preview
          </Button>
          {plan !== null && (
            <Button
              variant="primary"
              disabled={busy || blocked || ops.length === 0}
              onClick={apply}
            >
              Apply
            </Button>
          )}
          {plan !== null && (
            <Button
              disabled={busy}
              onClick={() => {
                setPlan(null);
                setApplied(null);
              }}
            >
              Discard
            </Button>
          )}
          {selected.length > 0 && (
            <span className="memory-setup-count text-muted text-sm">
              {selected.length} selected
            </span>
          )}
        </div>
      </Panel>

      {planError !== null && <Notice variant="err">{planError}</Notice>}
      {plan !== null && (
        <Panel title="Preview" className="memory-setup-preview">
          {(plan.verdict.blocking ?? []).map((line) => (
            <Notice key={line} variant="err">
              {line}
            </Notice>
          ))}
          {(plan.verdict.warnings ?? []).map((line) => (
            <Notice key={line} variant="warn">
              {line}
            </Notice>
          ))}
          {blocked ? (
            <p className="memory-setup-status text-muted">
              Nothing will be written while a blocking stands.
            </p>
          ) : ops.length === 0 ? (
            <p className="memory-setup-status text-muted">
              Nothing to change — everything selected is already wired.
            </p>
          ) : (
            <RegisterTable
              rows={ops}
              columns={opColumns}
              rowKey={(op: SetupOp) => `${op.agentId}/${op.kind}/${op.name}`}
              emptyLabel=""
            />
          )}
        </Panel>
      )}

      {applied !== null && (
        <Panel title="Applied" className="memory-setup-applied">
          {applyError !== null && <Notice variant="err">{applyError}</Notice>}
          {applied.outcomes.map((outcome) => (
            <p key={outcome.agentId} className="memory-setup-outcome cluster">
              <Tag variant={outcome.error ? 'err' : 'ok'}>
                {outcome.error ? 'failed' : 'wired'}
              </Tag>{' '}
              {outcome.agentId}:{' '}
              {outcome.error
                ? outcome.error
                : `${outcome.applied?.length ?? 0} change(s) applied`}
            </p>
          ))}
        </Panel>
      )}

      <Panel title="Wired agents" className="memory-setup-installs">
        <RegisterTable
          rows={installed}
          columns={installColumns(
            busy,
            repair,
            remove,
            canExclude ? exclude : null,
          )}
          rowKey={(install: SetupInstall) => install.agentId}
          emptyLabel="Nothing wired yet. Pick agents above and preview."
        />
      </Panel>
    </div>
  );
}

// The picker's row: who the agent is, what wiring would attach to (its image) and
// what grant the plugin needs (its group), whether a wiring exists already, and the
// button that puts it in the basket or takes it out. An agent already wired can be
// selected too — a re-apply of a complete wiring plans nothing and writes nothing,
// and the preview says so. With settings loaded (excludedIds not null), an agent not
// yet excluded can be excluded from here, before memory for all agents wires it.
function agentColumns(
  busy: boolean,
  selected: string[],
  toggle: (agentId: string) => void,
  excludedIds: string[] | null,
  exclude: (agentId: string, name: string) => void,
) {
  return [
    {
      key: 'agent',
      header: 'Agent',
      cell: (agent: SetupAgentOption) =>
        agent.name === agent.id ? agent.id : `${agent.name} (${agent.id})`,
    },
    {
      key: 'image',
      header: 'Image',
      cell: (agent: SetupAgentOption) =>
        agent.imageId === '' ? '—' : agent.imageId,
    },
    {
      key: 'group',
      header: 'Group',
      cell: (agent: SetupAgentOption) =>
        agent.groupId === '' ? '—' : agent.groupId,
    },
    {
      key: 'status',
      header: 'Status',
      cell: (agent: SetupAgentOption) =>
        agent.installed ? <Tag variant="ok">wired</Tag> : <Tag>not wired</Tag>,
    },
    {
      key: 'action',
      header: '',
      cell: (agent: SetupAgentOption) => (
        <span className="memory-setup-row-actions cluster gap-sm">
          <Button size="sm" disabled={busy} onClick={() => toggle(agent.id)}>
            {selected.includes(agent.id) ? 'Clear' : 'Select'}
          </Button>
          {excludedIds !== null && !excludedIds.includes(agent.id) && (
            <>
              {' '}
              <Button
                size="sm"
                disabled={busy}
                onClick={() => exclude(agent.id, agent.name || agent.id)}
              >
                Exclude
              </Button>
            </>
          )}
        </span>
      ),
    },
  ];
}

// The "Not getting memory" row: the agent, the backend's reason, and for a hand
// exclusion the way back. An agent managed elsewhere names its manager.
function ineligibleColumns(
  busy: boolean,
  includeAgain: (agentId: string) => void,
) {
  return [
    { key: 'agent', header: 'Agent', cell: (row: Ineligible) => row.name },
    {
      key: 'reason',
      header: 'Reason',
      cell: (row: Ineligible) =>
        row.reason === 'managed elsewhere' && row.managedBy
          ? `${row.reason} (${row.managedBy})`
          : row.reason,
    },
    {
      key: 'action',
      header: '',
      cell: (row: Ineligible) =>
        row.reason === 'excluded' ? (
          <Button
            size="sm"
            disabled={busy}
            onClick={() => includeAgain(row.agentId)}
          >
            Include again
          </Button>
        ) : null,
    },
  ];
}

// The preview's row: which agent, what kind of row lands on the image, and the
// plan's own sentence about it — the operator reads the reason, not just the name.
const opColumns = [
  { key: 'agent', header: 'Agent', cell: (op: SetupOp) => op.agentName },
  {
    key: 'kind',
    header: 'Change',
    cell: (op: SetupOp) => `${op.kind}: ${op.name}`,
  },
  { key: 'detail', header: 'Why', cell: (op: SetupOp) => op.detail },
];

// The installs row: the wiring's identity, when it was made and last kept, what
// drift the loop had to correct, and the two handbrakes — repair re-applies it,
// remove takes back exactly what it added.
function installColumns(
  busy: boolean,
  repair: (agentId: string) => void,
  remove: (agentId: string, name: string) => void,
  exclude: ((agentId: string, name: string) => void) | null,
) {
  const nameOf = (install: SetupInstall) =>
    install.agentName === '' ? install.agentId : install.agentName;
  return [
    {
      key: 'agent',
      header: 'Agent',
      cell: (install: SetupInstall) =>
        install.agentName === '' ? install.agentId : install.agentName,
    },
    {
      key: 'image',
      header: 'Image',
      cell: (install: SetupInstall) => install.imageId,
    },
    {
      key: 'wired',
      header: 'Wired',
      cell: (install: SetupInstall) => formatInstant(install.wiredAt),
    },
    {
      key: 'reconcile',
      header: 'Last kept',
      cell: (install: SetupInstall) =>
        formatInstant(install.lastReconcile ?? null),
    },
    {
      key: 'drift',
      header: 'Drift',
      cell: (install: SetupInstall) =>
        install.drift ? (
          <Tag variant="warn">{install.drift}</Tag>
        ) : (
          <Tag variant="ok">clean</Tag>
        ),
    },
    {
      key: 'actions',
      header: '',
      cell: (install: SetupInstall) => (
        <span className="memory-setup-row-actions cluster gap-sm">
          <Button
            size="sm"
            disabled={busy}
            onClick={() => repair(install.agentId)}
          >
            Repair
          </Button>{' '}
          {exclude !== null && (
            <>
              <Button
                size="sm"
                disabled={busy}
                onClick={() => exclude(install.agentId, nameOf(install))}
              >
                Exclude
              </Button>{' '}
            </>
          )}
          <Button
            size="sm"
            variant="danger"
            disabled={busy}
            onClick={() => remove(install.agentId, nameOf(install))}
          >
            Remove
          </Button>
        </span>
      ),
    },
  ];
}
