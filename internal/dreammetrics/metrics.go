// Package dreammetrics answers "what did dreaming do": per night and per agent, how many
// memories it merged away, sharpened and forgot, how the stores grew, and how the runs
// ended. It reads only the plugin's own tables, so a request never reaches mem0.
package dreammetrics

import (
	"context"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
)

const (
	// DefaultDays is the window when the caller names none; MaxDays the longest, which
	// is how long memory-count snapshots are kept.
	DefaultDays = 30
	MaxDays     = 90

	// forgetDivisor is the #32 forget-cap rule: one twentieth of an agent's memories per
	// day, never fewer than one.
	forgetDivisor = 20
)

// ClampDays brings a requested window into 1..MaxDays.
func ClampDays(days int) int {
	return min(max(days, 1), MaxDays)
}

// Metrics is the dreaming report over the last Days UTC days, today included.
type Metrics struct {
	Days   int            `json:"days"`
	Totals Totals         `json:"totals"`
	Nights []Night        `json:"nights"`
	Agents []AgentMetrics `json:"agents"`
}

// Totals sums the window. Merged counts memories merged away (the absorbed ones, not the
// survivor's rewrite).
type Totals struct {
	Runs          int `json:"runs"`
	Merged        int `json:"merged"`
	Sharpened     int `json:"sharpened"`
	Forgotten     int `json:"forgotten"`
	TimedOut      int `json:"timedOut"`
	FailedToStart int `json:"failedToStart"`
}

// Night is one UTC day, present even when nothing happened, so a chart has no gaps.
type Night struct {
	Day       string `json:"day"`
	Merged    int    `json:"merged"`
	Sharpened int    `json:"sharpened"`
	Forgotten int    `json:"forgotten"`
}

// Run is an agent's most recent dream as the console shows it. EventID keys the
// console's event page; DurationSeconds is nil while the run is going or when it never
// started.
type Run struct {
	Outcome         string     `json:"outcome"`
	StartedAt       *time.Time `json:"startedAt"`
	EndedAt         *time.Time `json:"endedAt"`
	DurationSeconds *int64     `json:"durationSeconds"`
	InvocationID    string     `json:"invocationId"`
	EventID         string     `json:"eventId"`
}

// RunView is the run as the console shows it.
func RunView(r dreamqueue.Run) *Run {
	return &Run{Outcome: r.Outcome, StartedAt: r.StartedAt, EndedAt: r.EndedAt, DurationSeconds: r.DurationSeconds(),
		InvocationID: r.InvocationID, EventID: r.EventID}
}

// AgentMetrics is one dreamed agent. MemoriesNow, RecalledShare and MemoryDelta come from
// the count snapshots in the window: the latest, its recalled share, and last minus first.
type AgentMetrics struct {
	AgentID       string  `json:"agentId"`
	Name          string  `json:"name"`
	LastRun       *Run    `json:"lastRun"`
	MemoriesNow   int     `json:"memoriesNow"`
	MemoryDelta   int     `json:"memoryDelta"`
	Merged        int     `json:"merged"`
	Sharpened     int     `json:"sharpened"`
	Forgotten     int     `json:"forgotten"`
	ForgetCap     int     `json:"forgetCap"`
	RecalledShare float64 `json:"recalledShare"`
}

type kinds struct{ merged, sharpened, forgotten int }

// Build assembles the report for the days ending at now. names maps agent id to display
// name; an agent missing from it is called "unknown". One AgentMetrics per binding.
func Build(ctx context.Context, act *activity.Store, q *dreamqueue.Store, binds []dream.Binding, names map[string]string, days int, now time.Time) (Metrics, error) {
	days = ClampDays(days)
	today := now.UTC().Truncate(24 * time.Hour)
	since := today.AddDate(0, 0, -(days - 1))

	changes, err := act.ChangeCounts(ctx, since)
	if err != nil {
		return Metrics{}, err
	}
	runs, err := q.Runs(ctx, since)
	if err != nil {
		return Metrics{}, err
	}

	m := Metrics{Days: days, Nights: make([]Night, days), Agents: []AgentMetrics{}}
	nightAt := make(map[string]int, days)
	for i := range m.Nights {
		d := since.AddDate(0, 0, i).Format("2006-01-02")
		m.Nights[i].Day = d
		nightAt[d] = i
	}
	perTarget := map[string]*kinds{}
	for _, c := range changes {
		i, ok := nightAt[c.Day]
		if !ok {
			continue
		}
		k := perTarget[c.Target]
		if k == nil {
			k = &kinds{}
			perTarget[c.Target] = k
		}
		switch c.Tool {
		case "merge_memories":
			m.Nights[i].Merged += c.N
			m.Totals.Merged += c.N
			k.merged += c.N
		case "update_memory":
			m.Nights[i].Sharpened += c.N
			m.Totals.Sharpened += c.N
			k.sharpened += c.N
		case "delete_memories":
			m.Nights[i].Forgotten += c.N
			m.Totals.Forgotten += c.N
			k.forgotten += c.N
		}
	}

	last := foldRuns(runs, &m.Totals)

	for _, b := range binds {
		name, ok := names[b.Target]
		if !ok {
			name = "unknown"
		}
		a := AgentMetrics{AgentID: b.Target, Name: name}
		if k := perTarget[b.Target]; k != nil {
			a.Merged, a.Sharpened, a.Forgotten = k.merged, k.sharpened, k.forgotten
		}
		if r, ok := last[b.Target]; ok {
			a.LastRun = RunView(r)
		}
		first, latest, err := act.MemoryCountEnds(ctx, b.Target, since)
		if err != nil {
			return Metrics{}, err
		}
		if latest != nil {
			a.MemoriesNow = latest.N
			a.MemoryDelta = latest.N - first.N
			if latest.N > 0 {
				a.RecalledShare = float64(latest.Recalled30) / float64(latest.N)
			}
		}
		a.ForgetCap = max(1, a.MemoriesNow/forgetDivisor)
		m.Agents = append(m.Agents, a)
	}
	return m, nil
}

// foldRuns adds the runs (oldest first) to the totals and returns each target's latest.
func foldRuns(runs []dreamqueue.Run, t *Totals) map[string]dreamqueue.Run {
	last := map[string]dreamqueue.Run{}
	for _, r := range runs {
		t.Runs++
		switch r.Outcome {
		case dreamqueue.OutcomeTimedOut:
			t.TimedOut++
		case dreamqueue.OutcomeFailedToStart:
			t.FailedToStart++
		}
		last[r.Target] = r
	}
	return last
}
