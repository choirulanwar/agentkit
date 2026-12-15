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
// error: approval UX inside a room is a host decision, and the
// engine stops rather than guessing.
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

// teamPrompt renders one member turn: roster, recent transcript,
// and the handoff convention. It is deliberately domain-free.
func teamPrompt(turn team.Turn) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %q in a shared room conversation with: ", turn.Member.Name)
	names := make([]string, 0, len(turn.Room.Members))
	for _, m := range turn.Room.Members {
		names = append(names, "@"+m.Name)
	}
	b.WriteString(strings.Join(names, ", "))
	b.WriteString(".\nReply as yourself, briefly and directly. To hand the conversation to another member, mention them like @Name in your reply.\n\nTranscript so far:\n")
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
