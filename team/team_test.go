package team_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	// Mentioned members run in parallel; transcript order is
	// completion order, so compare as a set.
	got := authors(msgs)
	sort.Strings(got)
	if strings.Join(got, ",") != "Beta,Gamma,user" {
		t.Fatalf("mentioned members = %v", authors(msgs))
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
	got := authors(msgs)
	sort.Strings(got)
	if strings.Join(got, ",") != "Alpha,Beta,Gamma,user" {
		t.Fatalf("all-member routing = %v", authors(msgs))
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

// Member names with spaces must be mentionable: the UI chip
// inserts "@Uji Penulis" verbatim, and only that member speaks.
func TestSpacedNameMentionRouting(t *testing.T) {
	rm := team.Room{
		ID: "r1", OwnerScope: "o", MaxTurns: 8,
		Members: []team.Member{
			{AgentID: "p1", Name: "Uji Penulis"},
			{AgentID: "e1", Name: "Uji Editor"},
		},
	}
	eng, _ := engine(t, rm, func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: turn.Member.Name + " here"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Uji Penulis halo, jawab satu kata")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Uji Penulis" {
		t.Fatalf("spaced mention routing = %s", got)
	}
}

// The longest name wins at an '@', and a name immediately
// extended by more name characters is not a mention.
func TestMentionLongestNameAndBoundary(t *testing.T) {
	rm := &team.Room{Members: []team.Member{
		{AgentID: "u1", Name: "Uji"},
		{AgentID: "p1", Name: "Uji Penulis"},
		{AgentID: "b1", Name: "Beta"},
	}}
	got := team.Mentions(rm, "@uji penulis and @Beta2 and @Uji, go")
	if len(got) != 2 || got[0].Name != "Uji Penulis" || got[1].Name != "Uji" {
		t.Fatalf("mentions = %+v", got)
	}
}

// Handoff by @mention of a spaced name queues that member next.
func TestSpacedNameHandoff(t *testing.T) {
	rm := team.Room{
		ID: "r1", OwnerScope: "o", MaxTurns: 8,
		Members: []team.Member{
			{AgentID: "p1", Name: "Uji Penulis"},
			{AgentID: "e1", Name: "Uji Editor"},
		},
	}
	eng, _ := engine(t, rm, func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		if turn.Member.Name == "Uji Penulis" {
			return team.Reply{Text: "draft done, @Uji Editor please review"}, nil
		}
		return team.Reply{Text: "reviewed"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Uji Penulis write it")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Uji Penulis,Uji Editor" {
		t.Fatalf("spaced handoff routing = %s", got)
	}
}

// Parallel proof: two mentioned members must overlap — the stub
// blocks each turn until both have entered; a sequential engine
// would time out.
func TestParallelFanOutOverlaps(t *testing.T) {
	entered := make(chan string, 2)
	release := make(chan struct{})
	var once sync.Once
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		entered <- turn.Member.Name
		if len(entered) == 2 {
			once.Do(func() { close(release) })
		}
		select {
		case <-release:
			return team.Reply{Text: turn.Member.Name + " done"}, nil
		case <-time.After(5 * time.Second):
			return team.Reply{}, errors.New("turns did not overlap")
		case <-ctx.Done():
			return team.Reply{}, ctx.Err()
		}
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Beta @Gamma kerjakan bareng")
	if err != nil {
		t.Fatalf("parallel run: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("msgs = %v, want user + 2 replies", authors(msgs))
	}
	// Direct multi-mention bypasses the coordinator entirely.
	for _, m := range msgs {
		if m.Author == "Alpha" {
			t.Fatalf("coordinator spoke despite direct mentions: %v", authors(msgs))
		}
	}
}

// No mention: coordinator routes, delegates to two members in
// parallel (visible assignment), then synthesizes. The
// unassigned member stays silent.
func TestCoordinatorDelegationFanOutAndSynthesis(t *testing.T) {
	rm := room(8)
	rm.Members = append(rm.Members, team.Member{AgentID: "d1", Name: "Delta"})
	var mu sync.Mutex
	var routingSeen, synthesisSeen bool
	eng, _ := engine(t, rm, func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		mu.Lock()
		routingSeen = routingSeen || turn.CoordinatorRouting
		synthesisSeen = synthesisSeen || turn.Synthesis
		mu.Unlock()
		switch turn.Member.Name {
		case "Alpha":
			if turn.Synthesis {
				return team.Reply{Text: "ringkasan: beres"}, nil
			}
			return team.Reply{Text: "@Beta riset dulu. @Gamma tulis caption."}, nil
		case "Beta":
			return team.Reply{Text: "riset selesai"}, nil
		case "Gamma":
			return team.Reply{Text: "caption selesai"}, nil
		}
		return team.Reply{Text: "Delta ikut bicara"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "siapkan konten hari ini")
	if err != nil {
		t.Fatal(err)
	}
	got := authors(msgs)
	if len(got) != 5 || got[0] != "user" || got[1] != "Alpha" || got[4] != "Alpha" {
		t.Fatalf("sequence = %v, want user,Alpha,{Beta,Gamma},Alpha", got)
	}
	middle := []string{got[2], got[3]}
	sort.Strings(middle)
	if strings.Join(middle, ",") != "Beta,Gamma" {
		t.Fatalf("fan-out = %v", got)
	}
	for _, name := range got {
		if name == "Delta" {
			t.Fatalf("unassigned member spoke: %v", got)
		}
	}
	if !routingSeen || !synthesisSeen {
		t.Fatalf("routing=%v synthesis=%v, want both", routingSeen, synthesisSeen)
	}
}

// Simple question, no mention: coordinator answers alone, no
// delegation, no synthesis, members silent.
func TestCoordinatorAnswersAlone(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		if turn.Member.Name != "Alpha" {
			t.Errorf("member %s spoke unassigned", turn.Member.Name)
		}
		return team.Reply{Text: "jawabannya 42"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "berapa 6x7?")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha" {
		t.Fatalf("sequence = %s", got)
	}
}

// Sequential dependency: coordinator hands to one member, who
// hands to the next; synthesis closes.
func TestSequentialHandoffChain(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		switch {
		case turn.Synthesis:
			return team.Reply{Text: "selesai semua"}, nil
		case turn.Member.Name == "Alpha":
			return team.Reply{Text: "@Beta mulai dari riset"}, nil
		case turn.Member.Name == "Beta":
			return team.Reply{Text: "riset beres, @Gamma lanjutkan"}, nil
		default:
			return team.Reply{Text: "caption beres"}, nil
		}
	})
	msgs, err := eng.Run(context.Background(), "r1", "buat konten")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha,Beta,Gamma,Alpha" {
		t.Fatalf("sequence = %s", got)
	}
}

// MaxTurns bounds total member turns even in a parallel round.
func TestMaxTurnsBoundsParallelRound(t *testing.T) {
	eng, _ := engine(t, room(2), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		return team.Reply{Text: "ok @Alpha @Beta @Gamma"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Beta @Gamma @Alpha semua")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 { // user + 2 turns max
		t.Fatalf("msgs = %v, want user + 2", authors(msgs))
	}
}

// Concurrency is bounded by MaxParallel.
func TestMaxParallelBound(t *testing.T) {
	rm := team.Room{ID: "r1", OwnerScope: "o", MaxTurns: 8}
	for _, name := range []string{"A", "B", "C", "D", "E"} {
		rm.Members = append(rm.Members, team.Member{AgentID: name, Name: name})
	}
	var inFlight, peak atomic.Int32
	store := team.NewMemoryStore()
	store.AddRoom(rm)
	eng := &team.Engine{Store: store, MaxParallel: 2, Runner: team.RunnerFunc(
		func(ctx context.Context, turn team.Turn) (team.Reply, error) {
			cur := inFlight.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			inFlight.Add(-1)
			return team.Reply{Text: "ok"}, nil
		})}
	msgs, err := eng.Run(context.Background(), "r1", "@A @B @C @D @E")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 {
		t.Fatalf("msgs = %v, want user + 5", authors(msgs))
	}
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency %d exceeds bound 2", peak.Load())
	}
	if peak.Load() < 2 {
		t.Fatalf("peak concurrency %d, fan-out never parallel", peak.Load())
	}
}

// Stop cancels every in-flight member turn.
func TestStopCancelsAllInFlight(t *testing.T) {
	entered := make(chan string, 2)
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		entered <- turn.Member.Name
		<-ctx.Done()
		return team.Reply{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := eng.Run(ctx, "r1", "@Beta @Gamma")
		done <- err
	}()
	<-entered
	<-entered
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
}

// One member's error (e.g. approval interrupt) does not deadlock
// or discard the parallel round: the other reply is appended,
// then the error returns and no further rounds happen.
func TestMemberErrorKeepsParallelReplies(t *testing.T) {
	eng, store := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		if turn.Member.Name == "Beta" {
			return team.Reply{}, errors.New("stopped for tool approval")
		}
		return team.Reply{Text: "gamma selesai @Alpha"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Beta @Gamma")
	if err == nil || !strings.Contains(err.Error(), "approval") {
		t.Fatalf("err = %v, want approval error", err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Gamma" {
		t.Fatalf("appended = %s, want user,Gamma", got)
	}
	transcript, _ := store.Transcript(context.Background(), "r1", 0)
	if len(transcript) != 2 {
		t.Fatalf("transcript = %v", authors(transcript))
	}
}

// Live 2026-12-16 duplicate: user mentioned @Alpha @Beta, both
// answered in parallel, Alpha's reply re-mentioned @Beta — Beta
// must not speak again and Alpha must not get a summary turn.
func TestReMentionOfSpokenMemberNoExtraTurn(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		switch turn.Member.Name {
		case "Alpha":
			return team.Reply{Text: "bagian saya beres, @Beta lanjutkan bagianmu"}, nil
		case "Beta":
			return team.Reply{Text: "bagian saya juga beres, terima kasih @Alpha"}, nil
		}
		return team.Reply{Text: "gamma ikut"}, nil
	})
	msgs, err := eng.Run(context.Background(), "r1", "@Alpha @Beta kerjakan bareng")
	if err != nil {
		t.Fatal(err)
	}
	got := authors(msgs)
	if len(got) != 3 || got[0] != "user" {
		t.Fatalf("sequence = %v, want user + exactly Alpha,Beta once each", got)
	}
	counts := map[string]int{}
	for _, name := range got[1:] {
		counts[name]++
	}
	if counts["Alpha"] != 1 || counts["Beta"] != 1 || counts["Gamma"] != 0 {
		t.Fatalf("counts = %v, want Alpha,Beta once, Gamma silent", counts)
	}
}

// Dedupe must not break a genuine handoff to a member who has
// not spoken yet, nor the coordinator synthesis after delegation
// (covered by TestCoordinatorDelegationFanOutAndSynthesis and
// TestSequentialHandoffChain; here the handoff target also
// re-mentions an already-spoken member).
func TestHandoffToUnspokenStillWorksDespiteReMention(t *testing.T) {
	eng, _ := engine(t, room(8), func(ctx context.Context, turn team.Turn) (team.Reply, error) {
		switch {
		case turn.Synthesis:
			return team.Reply{Text: "ringkasan akhir"}, nil
		case turn.Member.Name == "Alpha":
			return team.Reply{Text: "@Beta mulai"}, nil
		case turn.Member.Name == "Beta":
			return team.Reply{Text: "riset beres @Alpha, @Gamma lanjutkan"}, nil
		default:
			return team.Reply{Text: "caption beres, @Beta terima kasih"}, nil
		}
	})
	msgs, err := eng.Run(context.Background(), "r1", "buat konten")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(authors(msgs), ","); got != "user,Alpha,Beta,Gamma,Alpha" {
		t.Fatalf("sequence = %s, want user,Alpha,Beta,Gamma,Alpha(synthesis)", got)
	}
}
