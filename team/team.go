// Package team is agentkit's generic multi-agent room layer
// (v0.2): several plain agents share one transcript and take turns
// under simple, deterministic routing. It knows nothing about any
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
	Room       *Room
	Member     Member
	Transcript []Message // history before this reply, oldest first
	// Prompt is the newest message that triggered this turn (the
	// user message, or the previous member's reply on handoff).
	Prompt string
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

// Engine drives room conversations over a Store and a Runner.
type Engine struct {
	Store  Store
	Runner Runner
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
// members reply under the routing rules, appending each reply.
// It returns the messages appended by this call (user message
// first, then replies in speaking order).
//
// Routing, in order:
//  1. Members @mentioned in the user message speak, in mention
//     order, each at most once from the initial queue.
//  2. Else the coordinator member speaks.
//  3. Else every member speaks once, in room order.
//
// After each reply, a handoff (Reply.HandoffTo, or an @mention of
// another member in the reply text) queues that member next,
// ahead of the initial queue. The run stops when the queue empties
// or MaxTurns replies have been produced, whichever comes first —
// handoff loops can never run away.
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

	userMsg, err := e.Store.Append(ctx, Message{
		RoomID: roomID, Author: AuthorUser, Text: userText, CreatedAt: e.now(),
	})
	if err != nil {
		return nil, err
	}
	appended := []Message{userMsg}

	queue := initialQueue(room, userText)
	prompt := userText
	for turns := 0; len(queue) > 0 && turns < maxTurns; turns++ {
		member := queue[0]
		queue = queue[1:]

		transcript, err := e.Store.Transcript(ctx, roomID, 0)
		if err != nil {
			return appended, err
		}
		reply, err := e.Runner.Run(ctx, Turn{
			Room: room, Member: member, Transcript: transcript, Prompt: prompt,
		})
		if err != nil {
			return appended, fmt.Errorf("team: member %q turn: %w", member.Name, err)
		}
		msg, err := e.Store.Append(ctx, Message{
			RoomID: roomID, Author: member.Name, AgentID: member.AgentID,
			Text: reply.Text, CreatedAt: e.now(),
		})
		if err != nil {
			return appended, err
		}
		appended = append(appended, msg)
		prompt = reply.Text

		if next, ok := handoffTarget(room, member, reply); ok {
			queue = append([]Member{next}, queue...)
		}
	}
	return appended, nil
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

// handoffTarget resolves a reply's handoff: explicit HandoffTo
// first, else the first @mention of another member in the text.
// Self-handoffs are ignored.
func handoffTarget(room *Room, from Member, reply Reply) (Member, bool) {
	if reply.HandoffTo != "" {
		if m, ok := memberByName(room, reply.HandoffTo); ok && m.Name != from.Name {
			return m, true
		}
		return Member{}, false
	}
	for _, m := range Mentions(room, reply.Text) {
		if m.Name != from.Name {
			return m, true
		}
	}
	return Member{}, false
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
