// Package team is agentkit's generic multi-agent room layer
// (v0.2): several plain agents share one transcript — everyone
// listens — and speak only when addressed, under simple,
// deterministic routing with parallel fan-out. It knows nothing
// about any
// workflow or domain — members are agent identities plus display
// names, and what they do is decided by their own instructions and
// tools.
//
// The host owns storage and UI: rooms and transcripts live behind
// the Store interface, and actually running an agent is the Runner
// interface (agentkit's Kit.TeamRunner adapts Agent.Run to it).
// This package only owns the turn-taking semantics.
package team

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Member is one agent in a room. AgentID is the identity the
// Runner resolves (a host AgentSource ID or a file-agent name);
// Name is the display/mention name used in @mentions.
type Member struct {
	AgentID string `json:"agentId"`
	Name    string `json:"name"`
	// Coordinator marks the member who speaks first when a user
	// message mentions nobody. At most one member should carry it;
	// if several do, the first in room order wins.
	Coordinator bool `json:"coordinator,omitempty"`
}

// Room is one shared conversation between members.
type Room struct {
	ID string `json:"id"`
	// OwnerScope is the host scope that owns the room. The engine
	// passes it to the Runner so member agents resolve under the
	// owner's scope.
	OwnerScope string   `json:"ownerScope,omitempty"`
	Members    []Member `json:"members"`
	// MaxTurns bounds agent replies per user message (runaway
	// handoff protection). Zero = DefaultMaxTurns.
	MaxTurns  int       `json:"maxTurns,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// DefaultMaxTurns bounds one room run when Room.MaxTurns is zero.
const DefaultMaxTurns = 8

// Message is one transcript entry. Author is a member Name, or
// AuthorUser for the human.
type Message struct {
	ID        string    `json:"id,omitempty"`
	RoomID    string    `json:"roomId"`
	Author    string    `json:"author"`
	AgentID   string    `json:"agentId,omitempty"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

// AuthorUser is the transcript author name for human messages.
const AuthorUser = "user"

// Store persists rooms and transcripts. The host implements it
// over its own database; MemoryStore is the bundled in-memory
// implementation for tests and ephemeral hosts.
type Store interface {
	Room(ctx context.Context, roomID string) (*Room, error)
	Append(ctx context.Context, msg Message) (Message, error)
	// Transcript returns the room's messages in append order.
	// limit <= 0 means all.
	Transcript(ctx context.Context, roomID string, limit int) ([]Message, error)
}

// ErrRoomNotFound is returned (wrapped) by stores for unknown rooms.
var ErrRoomNotFound = errors.New("team: room not found")

// Turn is what a Runner receives for one member's reply.
type Turn struct {
	Room   *Room
	Member Member
	// Transcript is the shared room history before this round,
	// oldest first. Every member listens: the same snapshot is
	// context for every turn in a round, parallel members
	// included.
	Transcript []Message
	// Prompt is the newest message that triggered this turn (the
	// user message, or the previous round's replies on handoff).
	Prompt string
	// CoordinatorRouting marks the coordinator's opening turn for
	// a user message that mentioned nobody: the coordinator
	// decides who works — itself alone, several members in
	// parallel (mention each with its assignment), or one member
	// as a sequential handoff.
	CoordinatorRouting bool
	// Synthesis marks the coordinator's closing turn after a
	// delegation it made has completed: report/synthesize for the
	// user. Mentions in a synthesis reply do not delegate further.
	Synthesis bool
}

// Reply is one member's answer. HandoffTo optionally names the
// next member (by Name) who should speak; an @mention of another
// member inside Text is treated the same way when HandoffTo is
// empty.
type Reply struct {
	Text      string
	HandoffTo string
}

// Runner executes one member turn. Implementations typically run
// the member's agent with the transcript as context.
type Runner interface {
	Run(ctx context.Context, turn Turn) (Reply, error)
}

// RunnerFunc adapts a plain function to Runner.
type RunnerFunc func(ctx context.Context, turn Turn) (Reply, error)

// Run calls f.
func (f RunnerFunc) Run(ctx context.Context, turn Turn) (Reply, error) { return f(ctx, turn) }

// DefaultMaxParallel bounds concurrent member turns in one
// fan-out round when Engine.MaxParallel is zero. Bounded on
// purpose: unbounded fan-out is a provider 429 storm.
const DefaultMaxParallel = 4

// Engine drives room conversations over a Store and a Runner.
type Engine struct {
	Store  Store
	Runner Runner
	// MaxParallel bounds concurrent member turns per round.
	// Zero = DefaultMaxParallel; 1 = fully sequential.
	MaxParallel int
	// Now supplies timestamps; nil = time.Now.
	Now func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Run appends the user message to the room transcript, then lets
// members reply in rounds, appending each reply as it completes
// (transcript order is completion order). It returns the messages
// appended by this call (user message first).
//
// Addressing model — everyone listens (the shared transcript is
// every member's context), but speaking is addressed, never
// everyone-by-default noise:
//
//  1. Members @mentioned in the user message respond — exactly
//     those, in parallel when several, bypassing the coordinator.
//  2. Else the coordinator routes alone first: it may answer
//     itself (simple question, no mentions), delegate to several
//     members at once (mention each with its assignment — they
//     run in parallel), or hand off to one member (sequential
//     when a dependency exists). Its reply is the visible
//     assignment. When a delegation completes and nobody else is
//     queued, the coordinator gets one synthesis turn to report.
//  3. Else (no coordinator) every member speaks once, in
//     parallel, in room order.
//
// After each round, handoffs (Reply.HandoffTo, or @mentions of
// other members in reply text) form the next round, deduplicated;
// several targets run in parallel, one target is a sequential
// handoff. A member who already spoke in this run is never
// re-queued by a mention — directly-mentioned members answering
// in parallel routinely name each other, and that must not spawn
// duplicate turns (the one exception is the coordinator's
// synthesis turn after its own delegation). Unassigned members
// stay silent. The run stops when a
// round produces no handoffs or MaxTurns replies have been
// produced, whichever comes first — handoff loops can never run
// away, and MaxTurns counts every member turn, parallel or not.
//
// A member error (including a HITL approval interrupt surfaced by
// the Runner) does not deadlock its round: parallel members run
// to completion and their replies are appended, then Run returns
// the first error and no further rounds happen. Context
// cancellation reaches every in-flight member turn at once.
func (e *Engine) Run(ctx context.Context, roomID, userText string) ([]Message, error) {
	if e.Store == nil || e.Runner == nil {
		return nil, fmt.Errorf("team: Engine needs both Store and Runner")
	}
	room, err := e.Store.Room(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if len(room.Members) == 0 {
		return nil, fmt.Errorf("team: room %q has no members", roomID)
	}
	maxTurns := room.MaxTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	maxParallel := e.MaxParallel
	if maxParallel <= 0 {
		maxParallel = DefaultMaxParallel
	}
	var coordinator *Member
	for i := range room.Members {
		if room.Members[i].Coordinator {
			coordinator = &room.Members[i]
			break
		}
	}

	userMsg, err := e.Store.Append(ctx, Message{
		RoomID: roomID, Author: AuthorUser, Text: userText, CreatedAt: e.now(),
	})
	if err != nil {
		return nil, err
	}
	appended := []Message{userMsg}

	queue := initialQueue(room, userText)
	// The coordinator routes only when nobody was mentioned.
	routing := coordinator != nil && len(queue) == 1 && queue[0].Name == coordinator.Name &&
		len(Mentions(room, userText)) == 0
	prompt := userText
	turns := 0
	pendingSynthesis := false
	synthesis := false
	// spoken tracks every member who already had a turn in this
	// run. Mentions of them in later replies are references, not
	// new assignments — re-queueing them produced duplicate
	// turns when parallel members named each other (live
	// 2026-12-16: @Alfa @Beta both answered, Alfa's reply
	// re-mentioned @Beta, Beta spoke again, Alfa summarized).
	// The coordinator synthesis turn is exempt: it is queued by
	// the engine itself below, never by a mention.
	spoken := map[string]bool{}
	for len(queue) > 0 && turns < maxTurns {
		batch := queue
		if remaining := maxTurns - turns; len(batch) > remaining {
			batch = batch[:remaining]
		}
		for _, m := range batch {
			spoken[m.Name] = true
		}
		transcript, err := e.Store.Transcript(ctx, roomID, 0)
		if err != nil {
			return appended, err
		}
		results := e.runRound(ctx, room, batch, transcript, prompt, routing, synthesis, maxParallel)
		turns += len(batch)
		wasRouting := routing
		routing = false

		var firstErr error
		var next []Member
		seenNext := map[string]bool{}
		var roundTexts []string
		coordinatorDelegated := false
		coordinatorSpoke := false
		for _, res := range results {
			if res.err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("team: member %q turn: %w", res.member.Name, res.err)
				}
				continue
			}
			msg, err := e.Store.Append(ctx, Message{
				RoomID: roomID, Author: res.member.Name, AgentID: res.member.AgentID,
				Text: res.reply.Text, CreatedAt: e.now(),
			})
			if err != nil {
				return appended, err
			}
			appended = append(appended, msg)
			roundTexts = append(roundTexts, res.member.Name+": "+res.reply.Text)
			if coordinator != nil && res.member.Name == coordinator.Name {
				coordinatorSpoke = true
			}
			if synthesis {
				continue // synthesis never delegates further
			}
			for _, target := range handoffTargets(room, res.member, res.reply) {
				if spoken[target.Name] {
					continue // already spoke this run: reference, not a new turn
				}
				if coordinator != nil && res.member.Name == coordinator.Name && wasRouting {
					coordinatorDelegated = true
				}
				if !seenNext[target.Name] {
					seenNext[target.Name] = true
					next = append(next, target)
				}
			}
		}
		if firstErr != nil {
			return appended, firstErr
		}
		if coordinatorDelegated {
			pendingSynthesis = true
		} else if coordinatorSpoke && !synthesis {
			// The coordinator answered a handoff itself; that
			// reply is its report, no extra synthesis turn.
			pendingSynthesis = false
		}
		synthesis = false
		if len(next) == 0 && pendingSynthesis && coordinator != nil && turns < maxTurns {
			pendingSynthesis = false
			synthesis = true
			next = []Member{*coordinator}
		}
		queue = next
		if len(roundTexts) > 0 {
			prompt = strings.Join(roundTexts, "\n")
		}
	}
	return appended, nil
}

type roundResult struct {
	member Member
	reply  Reply
	err    error
}

// runRound executes one batch of member turns concurrently
// (bounded by maxParallel), all against the same transcript
// snapshot, and returns results in completion order.
func (e *Engine) runRound(ctx context.Context, room *Room, batch []Member, transcript []Message, prompt string, routing, synthesis bool, maxParallel int) []roundResult {
	results := make(chan roundResult, len(batch))
	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for _, member := range batch {
		wg.Add(1)
		go func(member Member) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- roundResult{member: member, err: ctx.Err()}
				return
			}
			reply, err := e.Runner.Run(ctx, Turn{
				Room: room, Member: member, Transcript: transcript, Prompt: prompt,
				CoordinatorRouting: routing && member.Coordinator,
				Synthesis:          synthesis && member.Coordinator,
			})
			results <- roundResult{member: member, reply: reply, err: err}
		}(member)
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	out := make([]roundResult, 0, len(batch))
	for res := range results {
		out = append(out, res)
	}
	return out
}

// initialQueue picks the first speakers for a user message:
// mentions, else coordinator, else everyone in room order.
func initialQueue(room *Room, userText string) []Member {
	if mentioned := Mentions(room, userText); len(mentioned) > 0 {
		return mentioned
	}
	for _, m := range room.Members {
		if m.Coordinator {
			return []Member{m}
		}
	}
	return append([]Member(nil), room.Members...)
}

// handoffTargets resolves a reply's handoffs: explicit
// HandoffTo plus every @mention of another member in the text,
// deduplicated in mention order. Self-handoffs are ignored.
// Several targets fan out in parallel next round; one target is
// a sequential handoff.
func handoffTargets(room *Room, from Member, reply Reply) []Member {
	var out []Member
	seen := map[string]bool{}
	add := func(m Member) {
		if m.Name != from.Name && !seen[m.Name] {
			seen[m.Name] = true
			out = append(out, m)
		}
	}
	if reply.HandoffTo != "" {
		if m, ok := memberByName(room, reply.HandoffTo); ok {
			add(m)
		}
	}
	for _, m := range Mentions(room, reply.Text) {
		add(m)
	}
	return out
}

func memberByName(room *Room, name string) (Member, bool) {
	for _, m := range room.Members {
		if strings.EqualFold(m.Name, name) {
			return m, true
		}
	}
	return Member{}, false
}

// Mentions returns the room members @mentioned in text, in order
// of first mention, deduplicated. Matching is case-insensitive on
// Member.Name and names may contain spaces ("@Uji Penulis"): at
// each '@' the longest member name that matches there wins, and
// the character after the name must not extend it (a letter,
// digit, '_' or '-' right after the name means the mention is of
// some longer word, not this member). Longest-first keeps "Uji"
// from stealing a mention meant for "Uji Penulis" when both are
// members.
func Mentions(room *Room, text string) []Member {
	members := append([]Member(nil), room.Members...)
	sort.SliceStable(members, func(i, j int) bool {
		return len(members[i].Name) > len(members[j].Name)
	})
	var out []Member
	seen := map[string]bool{}
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		rest := text[i+1:]
		for _, m := range members {
			if m.Name == "" || len(rest) < len(m.Name) {
				continue
			}
			if !strings.EqualFold(rest[:len(m.Name)], m.Name) {
				continue
			}
			if len(rest) > len(m.Name) && isMentionNameChar(rest[len(m.Name)]) {
				continue
			}
			if !seen[m.Name] {
				seen[m.Name] = true
				out = append(out, m)
			}
			i += len(m.Name)
			break
		}
	}
	return out
}

// isMentionNameChar reports whether c could extend a mention
// name, so "@Beta2" does not mention member "Beta".
func isMentionNameChar(c byte) bool {
	return c == '_' || c == '-' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') || c >= 0x80
}

// MemoryStore is an in-memory Store. Rooms are registered with
// AddRoom; transcripts live only for the process lifetime.
type MemoryStore struct {
	mu         sync.Mutex
	rooms      map[string]*Room
	transcript map[string][]Message
	seq        int
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{rooms: map[string]*Room{}, transcript: map[string][]Message{}}
}

// AddRoom registers (or replaces) a room definition.
func (s *MemoryStore) AddRoom(room Room) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := room
	s.rooms[room.ID] = &r
}

// Room returns a copy of the room definition.
func (s *MemoryStore) Room(ctx context.Context, roomID string) (*Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrRoomNotFound, roomID)
	}
	cp := *r
	cp.Members = append([]Member(nil), r.Members...)
	return &cp, nil
}

// Append adds a message, assigning an ID when absent.
func (s *MemoryStore) Append(ctx context.Context, msg Message) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rooms[msg.RoomID]; !ok {
		return Message{}, fmt.Errorf("%w: %q", ErrRoomNotFound, msg.RoomID)
	}
	if msg.ID == "" {
		s.seq++
		msg.ID = fmt.Sprintf("msg-%d", s.seq)
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	s.transcript[msg.RoomID] = append(s.transcript[msg.RoomID], msg)
	return msg, nil
}

// Transcript returns the room's messages in append order; a
// positive limit keeps only the newest limit messages.
func (s *MemoryStore) Transcript(ctx context.Context, roomID string, limit int) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rooms[roomID]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrRoomNotFound, roomID)
	}
	msgs := append([]Message(nil), s.transcript[roomID]...)
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].CreatedAt.Before(msgs[j].CreatedAt) })
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}
