package agentkit

import (
	"context"
	"fmt"
	"strings"

	"github.com/choirulanwar/agentkit/team"
)

// TeamRunner adapts the kit to team.Runner (v0.2): each member
// turn resolves the member's agent under the room's owner scope
// (AgentSource first, file agents as fallback) and runs it
// headlessly. The member's session thread is "team:<roomID>", so a
// member keeps its own continuity across room runs while the
// shared transcript is passed in the prompt for the parts it did
// not author.
//
// A member turn that stops on a HITL approval interrupt returns an
// error: approval UX inside a room is a host decision. Parallel
// members still finish and their replies land; the engine then
// returns the error rather than guessing.
func (k *Kit) TeamRunner() team.Runner {
	return team.RunnerFunc(func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		agent, err := k.AgentFor(ctx, turn.Room.OwnerScope, turn.Member.AgentID)
		if err != nil {
			return team.Reply{}, err
		}
		var text strings.Builder
		for ev, err := range agent.Run(ctx, RunRequest{
			ScopeID:  turn.Room.OwnerScope,
			ThreadID: "team:" + turn.Room.ID,
			Message:  teamPrompt(turn),
		}) {
			if err != nil {
				return team.Reply{}, err
			}
			switch ev.Type {
			case EventTextContent:
				text.WriteString(ev.Text)
			case EventInterrupt:
				return team.Reply{}, fmt.Errorf("agentkit: team member %q stopped for tool approval; resolve it in a direct session or adjust the agent's tool policy", turn.Member.Name)
			}
		}
		return team.Reply{Text: strings.TrimSpace(text.String())}, nil
	})
}

// teamPrompt renders one member turn: roster, addressing rules,
// recent transcript. It is deliberately domain-free. The rules
// encode the room model: everyone listens (shared transcript),
// speaking is addressed — direct @mentions bypass the
// coordinator, no mention means the coordinator routes, and
// unassigned members stay silent.
func teamPrompt(turn team.Turn) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %q in a shared room conversation with: ", turn.Member.Name)
	names := make([]string, 0, len(turn.Room.Members))
	for _, m := range turn.Room.Members {
		names = append(names, "@"+m.Name)
	}
	b.WriteString(strings.Join(names, ", "))
	b.WriteString(". Everyone in the room reads the shared transcript, but only addressed members speak.\n")
	switch {
	case turn.Synthesis:
		b.WriteString("The members you delegated to have finished; their replies are in the transcript. Report the outcome to the user: synthesize what was done, note anything unfinished or conflicting, and give the combined result. Mention nobody — this closes the task.\n")
	case turn.CoordinatorRouting:
		b.WriteString("You coordinate this team and the user's message mentioned nobody, so you route it. Decide who should work:\n" +
			"- Simple question or small task: answer it yourself, mention nobody.\n" +
			"- Work several members can do independently: delegate in this one reply — mention each assignee like @Name with a brief assignment. Mentioned members run in parallel, so only parallelize independent work.\n" +
			"- Work with a dependency: mention only the first member; they hand off when done.\n" +
			"Keep the assignment brief and visible. Do not do delegated work yourself, and do not mention members who are not needed — unassigned members stay silent. When the delegation finishes you will get a final turn to synthesize and report.\n")
	default:
		b.WriteString("You were addressed directly or assigned this work. Do your part and reply as yourself, briefly and directly. Other members may be working in parallel on their own parts — do not mention teammates who were already addressed or have already spoken; naming them does not help and must not restart their work. Mention another member like @Name only for a real handoff to someone who has not spoken yet and whose work yours depends on next (several mentions run in parallel; one mention is a sequential handoff). Do not mention the coordinator just to report completion — reporting is handled for you.\n")
	}
	b.WriteString("\nTranscript so far:\n")
	transcript := turn.Transcript
	if len(transcript) > 20 {
		transcript = transcript[len(transcript)-20:]
	}
	for _, msg := range transcript {
		fmt.Fprintf(&b, "%s: %s\n", msg.Author, msg.Text)
	}
	fmt.Fprintf(&b, "\nYour reply as %s:", turn.Member.Name)
	return b.String()
}
