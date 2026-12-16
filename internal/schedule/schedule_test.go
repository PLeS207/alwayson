package schedule

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/triageagent-dev/alwayson/internal/xray"
)

type fakeMem struct {
	mu    sync.Mutex
	notes map[string]xray.Note // by memory_key, the latest wins like Remember
}

func (m *fakeMem) Remember(_ context.Context, text, title, typ, about, _ string, extra map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notes == nil {
		m.notes = map[string]xray.Note{}
	}
	attrs := map[string]string{"type": typ, "about": about}
	for k, v := range extra {
		attrs[k] = v
	}
	m.notes[extra["memory_key"]] = xray.Note{QN: extra["memory_key"], Title: title, Text: text, Attrs: attrs}
	return nil
}

func (m *fakeMem) SearchMemory(_ context.Context, _, attr string, _ int) ([]xray.Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []xray.Note
	for _, n := range m.notes {
		if attr == "type="+n.Attrs["type"] {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *fakeMem) status(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notes["schedule:"+id].Attrs["status"]
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func newTest(run Runner, mem Memory) (*Scheduler, *clock) {
	c := &clock{now: time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)}
	s := New(Options{Run: run, Memory: mem, Workspace: "abox", Now: c.Now, Log: zerolog.Nop()})
	return s, c
}

func TestScheduleRunsWhenDue(t *testing.T) {
	mem := &fakeMem{}
	var got Job
	s, c := newTest(func(_ context.Context, j Job) (string, error) {
		got = j
		return "## Cluster report\nall good", nil
	}, mem)
	ctx := context.Background()

	j, err := s.Schedule(ctx, "cluster report", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != Pending || !j.DueAt.Equal(c.Now().Add(5*time.Minute)) {
		t.Fatalf("booking = %+v", j)
	}
	if mem.status(j.ID) != "pending" {
		t.Fatalf("booking not saved as pending: %q", mem.status(j.ID))
	}

	s.fireDue(ctx) // not due yet
	s.Wait()
	if cur, _ := s.Get(j.ID); cur.Status != Pending {
		t.Fatalf("ran early: %s", cur.Status)
	}

	c.add(5 * time.Minute)
	s.fireDue(ctx)
	s.Wait()
	cur, _ := s.Get(j.ID)
	if cur.Status != Done || !strings.Contains(cur.Result, "Cluster report") || got.Task != "cluster report" {
		t.Fatalf("after due: %+v (actor saw %+v)", cur, got)
	}
	if mem.status(j.ID) != "done" {
		t.Fatalf("result not saved: %q", mem.status(j.ID))
	}
}

func TestActorFailureIsRecorded(t *testing.T) {
	s, _ := newTest(func(context.Context, Job) (string, error) { return "", errors.New("model down") }, nil)
	j, _ := s.Schedule(context.Background(), "cluster report", 0)
	s.fireDue(context.Background())
	s.Wait()
	cur, _ := s.Get(j.ID)
	if cur.Status != Failed || cur.Error != "model down" {
		t.Fatalf("got %+v", cur)
	}
}

func TestScheduleLimits(t *testing.T) {
	s, _ := newTest(func(context.Context, Job) (string, error) { return "ok", nil }, nil)
	ctx := context.Background()
	if _, err := s.Schedule(ctx, "  ", time.Minute); err == nil {
		t.Fatal("empty task accepted")
	}
	if _, err := s.Schedule(ctx, "x", 25*time.Hour); err == nil {
		t.Fatal("delay over 24h accepted")
	}
	for i := 0; i < 10; i++ {
		if _, err := s.Schedule(ctx, "x", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Schedule(ctx, "x", time.Hour); err == nil {
		t.Fatal("11th waiting task accepted")
	}
}

// A restored agent (AX restore keeps files, not process memory) picks up
// bookings from x-ray, and a booking that was running is run again.
func TestRestoreFromMemory(t *testing.T) {
	mem := &fakeMem{}
	first, c := newTest(func(context.Context, Job) (string, error) { return "ok", nil }, mem)
	ctx := context.Background()
	waiting, _ := first.Schedule(ctx, "cluster report", 5*time.Minute)
	running, _ := first.Schedule(ctx, "events summary", 0)
	first.mu.Lock()
	first.jobs[running.ID].Status = Running
	first.mu.Unlock()
	first.persist(ctx, *first.jobs[running.ID])

	ran := make(chan string, 2)
	second := New(Options{Run: func(_ context.Context, j Job) (string, error) { ran <- j.ID; return "ok", nil },
		Memory: mem, Workspace: "abox", Now: c.Now, Log: zerolog.Nop()})
	second.restore(ctx)
	if len(second.List()) != 2 {
		t.Fatalf("restored %d bookings, want 2", len(second.List()))
	}
	second.fireDue(ctx)
	second.Wait()
	if id := <-ran; id != running.ID {
		t.Fatalf("ran %s first, want the interrupted %s", id, running.ID)
	}
	if cur, _ := second.Get(waiting.ID); cur.Status != Pending {
		t.Fatalf("waiting booking is %s", cur.Status)
	}
}
