package team_test

import (
	"context"
	"strings"
	"testing"

	"github.com/choirulanwar/agentkit/team"
)

func room(maxTurns int) team.Room {
	return team.Room{
		ID: "r1", OwnerScope: "o", MaxTurns: maxTurns,
		Members: []team.Member{
			{AgentID: "a1", Name: "Alpha", Coordinator: true},
			{AgentID: "b1", Name: "Beta"},
			{AgentID: "g1", Name: "Gamma"},
		},
	}
}

func engine(t *testing.T, rm team.Room, runner team.RunnerFunc) (*team.Engine, *team.MemoryStore) {
	t.Helper()
	store := team.NewMemoryStore()
	store.AddRoom(rm)
	return &team.Engine{Store: store, Runner: runner}, store
}

func authors(msgs []team.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Author
	}
	return out
}

func TestMentionRoutingOrder(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: turn.Member.Name + " here"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Gamma and @beta, go")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(authors(msgs), ",")
	if got != "user,Gamma,Beta" {
		t.Fatalf("mention order = %s", got)
	}
}

func TestCoordinatorFallback(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: "coordinating"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "anyone?")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha" {
		t.Fatalf("coordinator routing = %s", got)
	}
}

func TestAllMembersWhenNoCoordinator(t *testing.T) {
	rm := room(8)
	rm.Members[0].Coordinator = false
	eng, _ := engine(t, rm, func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: "ok"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "status?")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha,Beta,Gamma" {
		t.Fatalf("all-member routing = %s", got)
	}
}

func TestHandoffAndTurnBudget(t *testing.T) {
	// Alpha hands to Beta by mention, Beta hands back explicitly,
	// forever: MaxTurns must stop it.
	eng, store := engine(t, room(3), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		switch turn.Member.Name {
		case "Alpha":
			return team.Reply{Text: "@Beta your turn"}, nil
		case "Beta":
			return team.Reply{Text: "back", HandoffTo: "Alpha"}, nil
		}
		return team.Reply{Text: "?"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "start")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha,Beta,Alpha" {
		t.Fatalf("handoff sequence = %s", got)
	}
	transcript, err := store.Transcript(context.Background(), "r1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 4 {
		t.Fatalf("transcript len = %d", len(transcript))
	}
}

func TestSelfHandoffIgnored(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: "@Alpha note to self"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("self handoff looped: %+v", authors(msgs))
	}
}

func TestUnknownRoom(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{}, nil
	})
	if _, err := eng.Run(context.Background(), "nope", "hi"); err == nil {
		t.Fatal("expected error for unknown room")
	}
}
