// Package schedule is agentkit's generic routine layer (v0.2):
// cron-style schedule definitions plus the due-run semantics. It
// knows nothing about what a schedule does — Target and Payload
// are opaque strings the host interprets (an agent ID and a prompt
// is one use; anything else the host can run is equally valid).
//
// The host owns storage and the ticker: it persists schedules
// behind the Store interface and calls Engine.Tick periodically
// (every minute is typical). agentkit owns parsing, next-run
// computation and the missed-run policy. There is no proactive
// behavior here; a schedule fires only at its cron times.
package schedule

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schedule is one recurring routine definition.
type Schedule struct {
	ID string `json:"id"`
	// OwnerScope is the host scope that owns the schedule.
	OwnerScope string `json:"ownerScope,omitempty"`
	// Cron is a 5-field cron expression: minute hour day-of-month
	// month day-of-week. See ParseCron for the grammar. Empty when
	// RunAt is set (a one-shot schedule).
	Cron string `json:"cron,omitempty"`
	// RunAt, when non-zero, makes this a one-shot schedule: it
	// fires once at RunAt (coalesced to that time after downtime),
	// then the engine disables it. Cron is ignored.
	RunAt time.Time `json:"runAt,omitempty"`
	// Target and Payload are opaque to this package; the host's
	// run callback interprets them.
	Target  string `json:"target,omitempty"`
	Payload string `json:"payload,omitempty"`
	Enabled bool   `json:"enabled"`
	// LastRunAt is the scheduled time of the most recent firing
	// the engine has accounted for. Zero = never fired; the first
	// due time is then computed from CreatedAt.
	LastRunAt time.Time `json:"lastRunAt,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// Next returns the first fire time strictly after from, in from's
// location. It errors on an invalid cron expression. A one-shot
// schedule returns its RunAt when that is still ahead of from and
// it has not fired yet; otherwise the zero Time.
func (s Schedule) Next(from time.Time) (time.Time, error) {
	if !s.RunAt.IsZero() {
		if s.LastRunAt.IsZero() && s.RunAt.After(from) {
			return s.RunAt, nil
		}
		return time.Time{}, nil
	}
	c, err := ParseCron(s.Cron)
	if err != nil {
		return time.Time{}, err
	}
	return c.Next(from), nil
}

// Cron is a parsed 5-field cron expression.
type Cron struct {
	expr                          string
	minute, hour, dom, month, dow map[int]bool
	domRestricted, dowRestricted  bool
}

var monthNames = map[string]int{
	"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
	"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

var dowNames = map[string]int{
	"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
}

// ParseCron parses a standard 5-field cron expression:
//
//	minute hour day-of-month month day-of-week
//
// Each field accepts "*", single values, comma lists, ranges
// ("1-5") and steps ("*/15", "1-30/2"). Month and day-of-week
// accept three-letter English names (JAN, MON). Day-of-week 0 and
// 7 both mean Sunday. When both day-of-month and day-of-week are
// restricted, a day matches when either matches (standard cron OR
// semantics). No external dependency is involved.
func ParseCron(expr string) (*Cron, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("schedule: cron %q must have 5 fields (minute hour day-of-month month day-of-week), got %d", expr, len(fields))
	}
	c := &Cron{expr: expr}
	var err error
	if c.minute, err = parseField(fields[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("schedule: minute field: %w", err)
	}
	if c.hour, err = parseField(fields[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("schedule: hour field: %w", err)
	}
	if c.dom, err = parseField(fields[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("schedule: day-of-month field: %w", err)
	}
	if c.month, err = parseField(fields[3], 1, 12, monthNames); err != nil {
		return nil, fmt.Errorf("schedule: month field: %w", err)
	}
	if c.dow, err = parseField(fields[4], 0, 7, dowNames); err != nil {
		return nil, fmt.Errorf("schedule: day-of-week field: %w", err)
	}
	if c.dow[7] {
		c.dow[0] = true
		delete(c.dow, 7)
	}
	c.domRestricted = fields[2] != "*"
	c.dowRestricted = fields[4] != "*"
	return c, nil
}

// String returns the original expression.
func (c *Cron) String() string { return c.expr }

func parseField(field string, min, max int, names map[string]int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return nil, fmt.Errorf("empty list element in %q", field)
		}
		base, step := part, 1
		if i := strings.Index(part, "/"); i >= 0 {
			base = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("invalid step in %q", part)
			}
			step = n
		}
		lo, hi := min, max
		switch {
		case base == "*":
		case strings.Contains(base, "-"):
			bits := strings.SplitN(base, "-", 2)
			var err error
			if lo, err = parseValue(bits[0], names); err != nil {
				return nil, err
			}
			if hi, err = parseValue(bits[1], names); err != nil {
				return nil, err
			}
			if lo > hi {
				return nil, fmt.Errorf("range %q starts after it ends", base)
			}
		default:
			v, err := parseValue(base, names)
			if err != nil {
				return nil, err
			}
			lo, hi = v, v
			if step != 1 {
				// "5/15" means from 5 to the field max, stepped.
				hi = max
			}
		}
		if lo < min || hi > max {
			return nil, fmt.Errorf("value out of range %d-%d in %q", min, max, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("field %q matches nothing", field)
	}
	return out, nil
}

func parseValue(s string, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToUpper(s)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", s)
	}
	return v, nil
}

// matches reports whether t (truncated to the minute by callers)
// is a fire time.
func (c *Cron) matches(t time.Time) bool {
	if !c.minute[t.Minute()] || !c.hour[t.Hour()] || !c.month[int(t.Month())] {
		return false
	}
	domOK := c.dom[t.Day()]
	dowOK := c.dow[int(t.Weekday())]
	switch {
	case c.domRestricted && c.dowRestricted:
		return domOK || dowOK
	case c.domRestricted:
		return domOK
	case c.dowRestricted:
		return dowOK
	default:
		return true
	}
}

// Next returns the first fire time strictly after from, in from's
// location. The search is bounded to five years; an expression
// that never fires (e.g. February 30) returns the zero Time.
func (c *Cron) Next(from time.Time) time.Time {
	// Start at the next whole minute strictly after from.
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := from.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.month[int(t.Month())] {
			// Jump to the first day of the next month.
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.hour[t.Hour()] {
			t = t.Truncate(time.Hour).Add(time.Hour)
			continue
		}
		if c.minute[t.Minute()] {
			return t
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}
}

func (c *Cron) dayMatches(t time.Time) bool {
	domOK := c.dom[t.Day()]
	dowOK := c.dow[int(t.Weekday())]
	switch {
	case c.domRestricted && c.dowRestricted:
		return domOK || dowOK
	case c.domRestricted:
		return domOK
	case c.dowRestricted:
		return dowOK
	default:
		return true
	}
}

// Store persists schedules. The host implements it over its own
// database; MemoryStore is the bundled in-memory implementation.
type Store interface {
	// List returns every schedule (enabled or not); the engine
	// filters. Hosts with many schedules may return only enabled
	// ones — semantics are unchanged.
	List(ctx context.Context) ([]Schedule, error)
	// Update persists a schedule the engine mutated (LastRunAt).
	Update(ctx context.Context, s Schedule) error
}

// RunFunc is the host callback one due firing invokes.
// scheduledFor is the cron time being fired (which may be in the
// past after downtime; see Engine.Tick's coalescing policy).
type RunFunc func(ctx context.Context, s Schedule, scheduledFor time.Time) error

// Engine computes due firings over a Store. The host calls Tick
// from its own ticker; the engine itself starts no goroutines.
type Engine struct {
	Store Store
	Run   RunFunc
}

// Tick fires every enabled schedule that is due at now and returns
// how many firings ran. Policy:
//
//   - A schedule is due when its next fire time after LastRunAt
//     (or CreatedAt when never fired) is <= now.
//   - Missed firings coalesce: after downtime a schedule fires
//     ONCE, for its most recent missed time, not once per missed
//     slot. Routines are reminders to act, not a ledger to replay.
//   - LastRunAt advances to the fired scheduled time and is
//     persisted via Store.Update before the callback runs, so a
//     crashing callback cannot cause a refire loop; a callback
//     error is reported but the firing still counts as accounted.
//   - A one-shot schedule (RunAt set) fires once when RunAt is
//     reached, however late, and is persisted disabled with
//     LastRunAt = RunAt before the callback runs.
//   - One schedule's error does not stop the others; Tick returns
//     the first error after processing all due schedules.
func (e *Engine) Tick(ctx context.Context, now time.Time) (int, error) {
	if e.Store == nil || e.Run == nil {
		return 0, fmt.Errorf("schedule: Engine needs both Store and Run")
	}
	schedules, err := e.Store.List(ctx)
	if err != nil {
		return 0, err
	}
	sort.Slice(schedules, func(i, j int) bool { return schedules[i].ID < schedules[j].ID })

	fired := 0
	var firstErr error
	for _, s := range schedules {
		if !s.Enabled {
			continue
		}
		if !s.RunAt.IsZero() {
			if !s.LastRunAt.IsZero() || s.RunAt.After(now) {
				continue
			}
			due := s.RunAt
			s.LastRunAt = due
			s.Enabled = false
			if err := e.Store.Update(ctx, s); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("schedule %q: persist LastRunAt: %w", s.ID, err)
				}
				continue
			}
			fired++
			if err := e.Run(ctx, s, due); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("schedule %q run: %w", s.ID, err)
			}
			continue
		}
		cron, err := ParseCron(s.Cron)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("schedule %q: %w", s.ID, err)
			}
			continue
		}
		base := s.LastRunAt
		if base.IsZero() {
			base = s.CreatedAt
		}
		if base.IsZero() {
			base = now
		}
		// Walk forward to the most recent due slot (coalescing).
		var due time.Time
		for next := cron.Next(base); !next.IsZero() && !next.After(now); next = cron.Next(next) {
			due = next
		}
		if due.IsZero() {
			continue
		}
		s.LastRunAt = due
		if err := e.Store.Update(ctx, s); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("schedule %q: persist LastRunAt: %w", s.ID, err)
			}
			continue
		}
		fired++
		if err := e.Run(ctx, s, due); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("schedule %q run: %w", s.ID, err)
		}
	}
	return fired, firstErr
}

// MemoryStore is an in-memory Store for tests and ephemeral hosts.
type MemoryStore struct {
	schedules map[string]Schedule
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{schedules: map[string]Schedule{}}
}

// Put inserts or replaces a schedule.
func (s *MemoryStore) Put(sch Schedule) { s.schedules[sch.ID] = sch }

// List returns all schedules.
func (s *MemoryStore) List(ctx context.Context) ([]Schedule, error) {
	out := make([]Schedule, 0, len(s.schedules))
	for _, sch := range s.schedules {
		out = append(out, sch)
	}
	return out, nil
}

// Update persists a mutated schedule.
func (s *MemoryStore) Update(ctx context.Context, sch Schedule) error {
	s.schedules[sch.ID] = sch
	return nil
}
