package kittools

import (
	"encoding/json"
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// PlanStateKey is the session-state key holding the thread's plan
// (Bab 8.5). The plan lives in session state, so autocompact — which
// rewrites events, not state — cannot lose it.
const PlanStateKey = "agentkit:plan"

// GoalStateKey is the session-state key holding the accepted
// goal_complete record.
const GoalStateKey = "agentkit:goal"

// PlanStep is one step of a thread plan.
type PlanStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | done | skipped
}

// Plan is a thread's structured plan.
type Plan struct {
	Steps []PlanStep `json:"steps"`
}

// AllDone reports whether every step is done or skipped.
func (p *Plan) AllDone() bool {
	for _, s := range p.Steps {
		if s.Status != "done" && s.Status != "skipped" {
			return false
		}
	}
	return true
}

// ReadPlan reads the current plan from the invocation's session
// state (nil when no plan exists).
func ReadPlan(ctx agent.Context) *Plan {
	if ctx == nil || ctx.ReadonlyState() == nil {
		return nil
	}
	v, err := ctx.ReadonlyState().Get(PlanStateKey)
	if err != nil {
		return nil
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	var p Plan
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil
	}
	return &p
}

func writePlan(ctx agent.Context, p *Plan) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	actions := ctx.Actions()
	if actions.StateDelta == nil {
		actions.StateDelta = map[string]any{}
	}
	actions.StateDelta[PlanStateKey] = string(data)
	// Also update the live state so later reads in this run see it.
	if st := ctx.State(); st != nil {
		_ = st.Set(PlanStateKey, string(data))
	}
	return nil
}

type planSetArgs struct {
	Steps []PlanStep `json:"steps"`
}
type planUpdateArgs struct {
	Index  int    `json:"index"`
	Status string `json:"status"`
}
type emptyArgs struct{}

// PlanTools returns the plan tools of Bab 8.5: plan_set, plan_get,
// plan_update.
func PlanTools() ([]tool.Tool, error) {
	set, err := functiontool.New(functiontool.Config{
		Name:        "plan_set",
		Description: "Replace the thread plan with a new list of steps (each: title, status pending/in_progress/done/skipped).",
	}, func(ctx agent.Context, args planSetArgs) (map[string]any, error) {
		p := &Plan{Steps: args.Steps}
		for i := range p.Steps {
			if p.Steps[i].Status == "" {
				p.Steps[i].Status = "pending"
			}
		}
		if err := writePlan(ctx, p); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "steps": len(p.Steps)}, nil
	})
	if err != nil {
		return nil, err
	}
	get, err := functiontool.New(functiontool.Config{
		Name:        "plan_get",
		Description: "Read the thread's current plan.",
	}, func(ctx agent.Context, args emptyArgs) (map[string]any, error) {
		p := ReadPlan(ctx)
		if p == nil {
			return map[string]any{"plan": nil}, nil
		}
		steps := make([]any, len(p.Steps))
		for i, s := range p.Steps {
			steps[i] = map[string]any{"title": s.Title, "status": s.Status}
		}
		return map[string]any{"steps": steps, "allDone": p.AllDone()}, nil
	})
	if err != nil {
		return nil, err
	}
	upd, err := functiontool.New(functiontool.Config{
		Name:        "plan_update",
		Description: "Set one plan step's status by index (0-based).",
	}, func(ctx agent.Context, args planUpdateArgs) (map[string]any, error) {
		p := ReadPlan(ctx)
		if p == nil {
			return nil, fmt.Errorf("no plan exists; call plan_set first")
		}
		if args.Index < 0 || args.Index >= len(p.Steps) {
			return nil, fmt.Errorf("step index %d out of range", args.Index)
		}
		switch args.Status {
		case "pending", "in_progress", "done", "skipped":
		default:
			return nil, fmt.Errorf("invalid status %q", args.Status)
		}
		p.Steps[args.Index].Status = args.Status
		if err := writePlan(ctx, p); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "allDone": p.AllDone()}, nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{set, get, upd}, nil
}

type goalArgs struct {
	Summary string `json:"summary"`
}

type goalResult struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// GoalCompleteTool is the goal_complete tool of Bab 8.4: a
// subagent reports completion; the tool validates before accepting
// — a non-empty summary is required and, when the thread has a
// plan, every step must be done or skipped.
func GoalCompleteTool() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "goal_complete",
		Description: "Report the assigned goal as complete with a summary. Completion is validated: a summary is required and any thread plan must be fully done/skipped.",
	}, func(ctx agent.Context, args goalArgs) (goalResult, error) {
		if args.Summary == "" {
			return goalResult{Accepted: false, Reason: "summary is required"}, nil
		}
		if p := ReadPlan(ctx); p != nil && len(p.Steps) > 0 && !p.AllDone() {
			return goalResult{Accepted: false, Reason: "plan has unfinished steps"}, nil
		}
		rec, _ := json.Marshal(map[string]any{"summary": args.Summary})
		actions := ctx.Actions()
		if actions.StateDelta == nil {
			actions.StateDelta = map[string]any{}
		}
		actions.StateDelta[GoalStateKey] = string(rec)
		if st := ctx.State(); st != nil {
			_ = st.Set(GoalStateKey, string(rec))
		}
		return goalResult{Accepted: true}, nil
	})
}
