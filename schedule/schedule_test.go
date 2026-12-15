package schedule_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/choirulanwar/agentkit/schedule"
)

func mustNext(t *testing.T, expr string, from time.Time) time.Time {
	t.Helper()
	c, err := schedule.ParseCron(expr)
	if err != nil {
		t.Fatalf("ParseCron(%q): %v", expr, err)
	}
	return c.Next(from)
}

func TestCronNext(t *testing.T) {
	loc := time.FixedZone("WIB", 7*3600)
	cases := []struct {
		expr string
		from time.Time
		want time.Time
	}{
		{"* * * * *", time.Date(2026, 12, 16, 10, 0, 30, 0, loc), time.Date(2026, 12, 16, 10, 1, 0, 0, loc)},
		{"0 9 * * *", time.Date(2026, 12, 16, 10, 0, 0, 0, loc), time.Date(2026, 12, 17, 9, 0, 0, 0, loc)},
		{"*/15 * * * *", time.Date(2026, 12, 16, 10, 7, 0, 0, loc), time.Date(2026, 12, 16, 10, 15, 0, 0, loc)},
		{"30 8 * * MON-FRI", time.Date(2026, 12, 18, 9, 0, 0, 0, loc), time.Date(2026, 12, 21, 8, 30, 0, 0, loc)}, // Fri -> Mon
		{"0 0 1 JAN *", time.Date(2026, 12, 16, 0, 0, 0, 0, loc), time.Date(2027, 1, 1, 0, 0, 0, 0, loc)},
		{"0 12 15 * SAT", time.Date(2026, 12, 16, 0, 0, 0, 0, loc), time.Date(2026, 12, 19, 12, 0, 0, 0, loc)}, // dom/dow OR: Sat 19th before Jan 15
		{"0 0 29 2 *", time.Date(2027, 3, 1, 0, 0, 0, 0, loc), time.Date(2028, 2, 29, 0, 0, 0, 0, loc)},        // leap day
		{"5/20 * * * *", time.Date(2026, 12, 16, 10, 6, 0, 0, loc), time.Date(2026, 12, 16, 10, 25, 0, 0, loc)},
		{"0 9,17 * * *", time.Date(2026, 12, 16, 10, 0, 0, 0, loc), time.Date(2026, 12, 16, 17, 0, 0, 0, loc)},
		{"0 0 * * 7", time.Date(2026, 12, 16, 0, 0, 0, 0, loc), time.Date(2026, 12, 20, 0, 0, 0, 0, loc)}, // 7 = Sunday
	}
	for _, tc := range cases {
		got := mustNext(t, tc.expr, tc.from)
		if !got.Equal(tc.want) {
			t.Errorf("%q from %v = %v, want %v", tc.expr, tc.from, got, tc.want)
		}
	}
	// Impossible date never fires.
	if got := mustNext(t, "0 0 30 2 *", time.Date(2026, 1, 1, 0, 0, 0, 0, loc)); !got.IsZero() {
		t.Errorf("Feb 30 next = %v, want zero", got)
	}
}

func TestCronParseErrors(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *",
		"*/0 * * * *", "5-1 * * * *", "x * * * *", "* * * FOO *",
		"1,,2 * * * *",
	} {
		if _, err := schedule.ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q) must fail", expr)
		}
	}
}

func TestEngineTickCoalescesAndPersists(t *testing.T) {
	store := schedule.NewMemoryStore()
	created := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	store.Put(schedule.Schedule{
		ID: "hourly", Cron: "0 * * * *", Target: "agent-1", Payload: "ping",
		Enabled: true, CreatedAt: created,
	})
	store.Put(schedule.Schedule{
		ID: "off", Cron: "0 * * * *", Enabled: false, CreatedAt: created,
	})
	var runs []time.Time
	eng := &schedule.Engine{Store: store, Run: func(ctx context.Context, s schedule.Schedule, at time.Time) error {
		runs = append(runs, at)
		return nil
	}}

	// 3.5 hours later: three missed slots coalesce into one firing
	// for the most recent slot.
	now := time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)
	fired, err := eng.Tick(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if fired != 1 || len(runs) != 1 {
		t.Fatalf("fired=%d runs=%v", fired, runs)
	}
	if want := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC); !runs[0].Equal(want) {
		t.Fatalf("coalesced slot = %v, want %v", runs[0], want)
	}
	// Tick again at the same time: nothing due.
	fired, err = eng.Tick(context.Background(), now)
	if err != nil || fired != 0 {
		t.Fatalf("second tick fired=%d err=%v", fired, err)
	}
	// Next hour fires again.
	fired, err = eng.Tick(context.Background(), time.Date(2026, 12, 16, 12, 0, 1, 0, time.UTC))
	if err != nil || fired != 1 {
		t.Fatalf("third tick fired=%d err=%v", fired, err)
	}
}

func TestEngineTickCallbackErrorStillAccounts(t *testing.T) {
	store := schedule.NewMemoryStore()
	store.Put(schedule.Schedule{
		ID: "s1", Cron: "* * * * *", Enabled: true,
		CreatedAt: time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC),
	})
	boom := errors.New("boom")
	eng := &schedule.Engine{Store: store, Run: func(ctx context.Context, s schedule.Schedule, at time.Time) error {
		return boom
	}}
	now := time.Date(2026, 12, 16, 8, 5, 0, 0, time.UTC)
	fired, err := eng.Tick(context.Background(), now)
	if fired != 1 || !errors.Is(err, boom) {
		t.Fatalf("fired=%d err=%v", fired, err)
	}
	// LastRunAt advanced despite the error: no refire loop.
	eng.Run = func(ctx context.Context, s schedule.Schedule, at time.Time) error { return nil }
	fired, err = eng.Tick(context.Background(), now)
	if err != nil || fired != 0 {
		t.Fatalf("refire after error: fired=%d err=%v", fired, err)
	}
}

func TestEngineTickOneShot(t *testing.T) {
	store := schedule.NewMemoryStore()
	runAt := time.Date(2026, 12, 16, 10, 5, 0, 0, time.UTC)
	store.Put(schedule.Schedule{
		ID: "once", RunAt: runAt, Target: "agent-1", Payload: "ping",
		Enabled: true, CreatedAt: runAt.Add(-5 * time.Minute),
	})
	var runs []time.Time
	eng := &schedule.Engine{Store: store, Run: func(ctx context.Context, s schedule.Schedule, at time.Time) error {
		runs = append(runs, at)
		return nil
	}}
	// Before RunAt: nothing fires.
	fired, err := eng.Tick(context.Background(), runAt.Add(-time.Second))
	if err != nil || fired != 0 {
		t.Fatalf("early tick fired=%d err=%v", fired, err)
	}
	// Long after RunAt (downtime): fires exactly once, for RunAt.
	fired, err = eng.Tick(context.Background(), runAt.Add(2*time.Hour))
	if err != nil || fired != 1 || len(runs) != 1 || !runs[0].Equal(runAt) {
		t.Fatalf("due tick fired=%d runs=%v err=%v", fired, runs, err)
	}
	// Persisted disabled + accounted: never refires.
	all, _ := store.List(context.Background())
	if len(all) != 1 || all[0].Enabled || !all[0].LastRunAt.Equal(runAt) {
		t.Fatalf("persisted one-shot = %+v", all)
	}
	fired, err = eng.Tick(context.Background(), runAt.Add(3*time.Hour))
	if err != nil || fired != 0 {
		t.Fatalf("refire tick fired=%d err=%v", fired, err)
	}
	// Next() agrees: ahead before firing, zero after.
	fresh := schedule.Schedule{RunAt: runAt}
	if next, err := fresh.Next(runAt.Add(-time.Minute)); err != nil || !next.Equal(runAt) {
		t.Fatalf("Next before = %v err=%v", next, err)
	}
	if next, err := all[0].Next(runAt.Add(-time.Minute)); err != nil || !next.IsZero() {
		t.Fatalf("Next after firing = %v err=%v", next, err)
	}
}
