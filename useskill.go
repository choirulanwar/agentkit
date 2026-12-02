package agentkit

import (
	"fmt"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// loadedSkillsStateKey tracks which skill bodies a thread has
// loaded (Bab 6.2: a loaded skill stays active for the thread).
const loadedSkillsStateKey = "agentkit:skills_loaded"

type useSkillArgs struct {
	Name string `json:"name"`
}

// useSkillTool builds the use_skill tool over a snapshot of the
// global skills directory: the only path by which a SKILL.md body
// enters a run (progressive disclosure, Bab 6.2).
func (k *Kit) useSkillTool(skills []Skill) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "use_skill",
		Description: "Load the full instructions of a skill from the global skills directory by name. The skill stays active for this thread.",
	}, func(ctx agent.Context, args useSkillArgs) (map[string]any, error) {
		sk, ok := FindSkill(skills, args.Name)
		if !ok {
			return nil, fmt.Errorf("skill %q not found in the global directory", args.Name)
		}
		// Record the load in session state.
		if ctx.ReadonlyState() != nil {
			prev, _ := ctx.ReadonlyState().Get(loadedSkillsStateKey)
			prevStr, _ := prev.(string)
			if !strings.Contains(","+prevStr+",", ","+sk.Name+",") {
				joined := sk.Name
				if prevStr != "" {
					joined = prevStr + "," + sk.Name
				}
				actions := ctx.Actions()
				if actions.StateDelta == nil {
					actions.StateDelta = map[string]any{}
				}
				actions.StateDelta[loadedSkillsStateKey] = joined
				if st := ctx.State(); st != nil {
					_ = st.Set(loadedSkillsStateKey, joined)
				}
			}
		}
		if rs := k.runStateFor(ctx); rs != nil {
			k.emit(Event{Type: EventSkillLoaded, ThreadID: rs.threadID, ToolName: sk.Name})
		}
		return map[string]any{
			"skill":        sk.Name,
			"instructions": sk.Body,
		}, nil
	})
}

// parseSkillPrefix detects a leading /<skill-name> in a user
// message (Bab 6.2 path b). Returns the skill name and the
// remaining message.
func parseSkillPrefix(msg string, skills []Skill) (string, string, bool) {
	msg = strings.TrimSpace(msg)
	if !strings.HasPrefix(msg, "/") {
		return "", msg, false
	}
	name, rest, _ := strings.Cut(msg[1:], " ")
	name = strings.TrimSpace(name)
	if _, ok := FindSkill(skills, name); !ok {
		return "", msg, false
	}
	return name, strings.TrimSpace(rest), true
}
