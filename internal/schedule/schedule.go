// Package schedule books deferred agent tasks, for example "cluster report in
// 5 minutes". The chat model books a task with schedule_task and answers right
// away; when the task is due, a task actor (its own goroutine, timeout and chat
// engine without scheduling tools) does the work, and the result is shown in
// the UI chat by the main agent.
//
// Bookings and results are saved to x-ray memory (type=scheduled,
// memory_key=schedule:<id>). An AX/Substrate restore keeps files but not
// process memory, so on start the scheduler reloads waiting bookings from
// memory and runs the ones that came due while the agent was asleep.
package schedule

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/triageagent-dev/alwayson/internal/xray"
)

// Status of a booking.
type Status string

const (
	Pending Status = "pending"
	Running Status = "running"
	Done    Status = "done"
	Failed  Status = "failed"
)

// MemoryType is the x-ray note type of bookings.
const MemoryType = "scheduled"

// Job is one booking.
type Job struct {
	ID         string    `json:"id"`
	Task       string    `json:"task"`
	CreatedAt  time.Time `json:"created_at"`
	DueAt      time.Time `json:"due_at"`
	Status     Status    `json:"status"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Result     string    `json:"result,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// Runner is the task actor: it does the job and returns the result text.
type Runner func(ctx context.Context, job Job) (string, error)

// Memory is the x-ray surface used to keep bookings (*xray.Client).
type Memory interface {
	Remember(ctx context.Context, text, title, typ, about, ttl string, extra map[string]string) error
	SearchMemory(ctx context.Context, query, attr string, limit int) ([]xray.Note, error)
}

// Options configure a Scheduler.
type Options struct {
	Run        Runner
	Memory     Memory // optional; nil keeps bookings in process memory only
	Workspace  string
	Timeout    time.Duration // per task actor run, default 4m
	MaxPending int           // default 10
	MaxDelay   time.Duration // default 24h
	Tick       time.Duration // due check interval, default 1s
	TTL        string        // memory TTL, default 7d
	Now        func() time.Time
	Log        zerolog.Logger
}

// Scheduler keeps bookings and starts a task actor for each one when due.
type Scheduler struct {
	o    Options
	mu   sync.Mutex
	jobs map[string]*Job
	wg   sync.WaitGroup
}

// New returns a Scheduler with defaults filled in.
func New(o Options) *Scheduler {
	if o.Timeout <= 0 {
		o.Timeout = 4 * time.Minute
	}
	if o.MaxPending <= 0 {
		o.MaxPending = 10
	}
	if o.MaxDelay <= 0 {
		o.MaxDelay = 24 * time.Hour
	}
	if o.Tick <= 0 {
		o.Tick = time.Second
	}
	if o.TTL == "" {
		o.TTL = "7d"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.Log = o.Log.With().Str("component", "scheduler").Logger()
	return &Scheduler{o: o, jobs: map[string]*Job{}}
}

// Schedule books task to run after in. It returns at once.
func (s *Scheduler) Schedule(ctx context.Context, task string, in time.Duration) (Job, error) {
	task = oneLine(task, 300)
	if task == "" {
		return Job{}, fmt.Errorf("task is empty")
	}
	if in < 0 || in > s.o.MaxDelay {
		return Job{}, fmt.Errorf("delay %s is out of range (0 to %s)", in, s.o.MaxDelay)
	}
	if s.o.Run == nil {
		return Job{}, fmt.Errorf("scheduler has no task actor")
	}
	now := s.o.Now()
	s.mu.Lock()
	waiting := 0
	for _, j := range s.jobs {
		if j.Status == Pending || j.Status == Running {
			waiting++
		}
	}
	if waiting >= s.o.MaxPending {
		s.mu.Unlock()
		return Job{}, fmt.Errorf("too many waiting tasks (%d, max %d)", waiting, s.o.MaxPending)
	}
	j := &Job{ID: newID(), Task: task, CreatedAt: now, DueAt: now.Add(in), Status: Pending}
	s.jobs[j.ID] = j
	out := *j
	s.mu.Unlock()

	s.persist(ctx, out)
	s.o.Log.Info().Str("job", out.ID).Str("task", out.Task).Time("due_at", out.DueAt).Msg("task booked")
	return out, nil
}

// List returns all bookings, newest first.
func (s *Scheduler) List() []Job {
	s.mu.Lock()
	out := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, *j)
	}
	s.mu.Unlock()
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	return out
}

// Get returns one booking.
func (s *Scheduler) Get(id string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return Job{}, false
	}
	return *j, true
}

// Start reloads waiting bookings from memory and checks for due ones every
// Tick until ctx ends.
func (s *Scheduler) Start(ctx context.Context) {
	s.restore(ctx)
	go func() {
		t := time.NewTicker(s.o.Tick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.fireDue(ctx)
			}
		}
	}()
}

// Wait blocks until running task actors finish (used by tests and shutdown).
func (s *Scheduler) Wait() { s.wg.Wait() }

// fireDue starts a task actor for every due booking.
func (s *Scheduler) fireDue(ctx context.Context) {
	now := s.o.Now()
	var due []Job
	s.mu.Lock()
	for _, j := range s.jobs {
		if j.Status == Pending && !j.DueAt.After(now) {
			j.Status = Running
			j.StartedAt = now
			due = append(due, *j)
		}
	}
	s.mu.Unlock()
	for _, j := range due {
		s.wg.Add(1)
		go s.runActor(ctx, j)
	}
}

func (s *Scheduler) runActor(ctx context.Context, j Job) {
	defer s.wg.Done()
	s.persist(ctx, j)
	s.o.Log.Info().Str("job", j.ID).Str("task", j.Task).Dur("late", s.o.Now().Sub(j.DueAt)).Msg("task actor started")
	actx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	start := time.Now()
	out, err := s.o.Run(actx, j)

	s.mu.Lock()
	cur, ok := s.jobs[j.ID]
	if !ok {
		s.mu.Unlock()
		return
	}
	cur.FinishedAt = s.o.Now()
	if err != nil {
		cur.Status = Failed
		cur.Error = err.Error()
	} else {
		cur.Status = Done
		cur.Result = strings.TrimSpace(out)
	}
	final := *cur
	s.mu.Unlock()

	s.persist(ctx, final)
	ev := s.o.Log.Info()
	if err != nil {
		ev = s.o.Log.Warn().Err(err)
	}
	ev.Str("job", final.ID).Str("status", string(final.Status)).Int64("latency_ms", time.Since(start).Milliseconds()).
		Int("result_chars", len(final.Result)).Msg("task actor finished")
}

// persist saves the booking to x-ray memory. memory_key identity makes
// Remember replace the older note when the status changes.
func (s *Scheduler) persist(ctx context.Context, j Job) {
	if s.o.Memory == nil {
		return
	}
	text := "Scheduled task: " + j.Task
	switch j.Status {
	case Done:
		text = clip(j.Result, 8000)
	case Failed:
		text = "Scheduled task failed: " + j.Error
	}
	extra := map[string]string{
		"memory_key": "schedule:" + j.ID,
		"workspace":  s.o.Workspace,
		"status":     string(j.Status),
		"task":       oneLine(j.Task, 200),
		"created_at": j.CreatedAt.UTC().Format(time.RFC3339),
		"due_at":     j.DueAt.UTC().Format(time.RFC3339),
	}
	if !j.FinishedAt.IsZero() {
		extra["finished_at"] = j.FinishedAt.UTC().Format(time.RFC3339)
	}
	// A context of its own: a booking is still saved while ctx is ending.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := s.o.Memory.Remember(pctx, text, "scheduled "+j.ID+" "+oneLine(j.Task, 60), MemoryType, s.o.Workspace, s.o.TTL, extra); err != nil {
		s.o.Log.Warn().Err(err).Str("job", j.ID).Str("status", string(j.Status)).Msg("save booking to x-ray failed")
	}
}

// restore loads bookings from x-ray memory. A booking that was running when
// the agent stopped is booked again: its task actor never finished.
func (s *Scheduler) restore(ctx context.Context) {
	if s.o.Memory == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	notes, err := s.o.Memory.SearchMemory(rctx, "scheduled", "type="+MemoryType, 50)
	if err != nil {
		s.o.Log.Warn().Err(err).Msg("load bookings from x-ray failed; starting empty")
		return
	}
	loaded, requeued := 0, 0
	s.mu.Lock()
	for _, n := range notes {
		j, ok := jobFromNote(n, s.o.Workspace)
		if !ok {
			continue
		}
		if _, exists := s.jobs[j.ID]; exists {
			continue
		}
		if j.Status == Running {
			j.Status = Pending
			requeued++
		}
		s.jobs[j.ID] = &j
		loaded++
	}
	s.mu.Unlock()
	s.o.Log.Info().Int("loaded", loaded).Int("requeued", requeued).Msg("bookings loaded from x-ray")
}

func jobFromNote(n xray.Note, workspace string) (Job, bool) {
	a := n.Attrs
	key := a["memory_key"]
	if !strings.HasPrefix(key, "schedule:") {
		return Job{}, false
	}
	if workspace != "" && a["workspace"] != "" && a["workspace"] != workspace {
		return Job{}, false
	}
	j := Job{ID: strings.TrimPrefix(key, "schedule:"), Task: a["task"], Status: Status(a["status"])}
	j.CreatedAt, _ = time.Parse(time.RFC3339, a["created_at"])
	due, err := time.Parse(time.RFC3339, a["due_at"])
	if err != nil || j.ID == "" {
		return Job{}, false
	}
	j.DueAt = due
	j.FinishedAt, _ = time.Parse(time.RFC3339, a["finished_at"])
	switch j.Status {
	case Pending, Running:
	case Done:
		j.Result = n.Text
	case Failed:
		j.Error = strings.TrimPrefix(n.Text, "Scheduled task failed: ")
	default:
		return Job{}, false
	}
	return j, true
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "sch-" + hex.EncodeToString(b)
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, max)
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
