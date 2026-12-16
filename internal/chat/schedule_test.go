package chat

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/triageagent-dev/alwayson/internal/llm"
	"github.com/triageagent-dev/alwayson/internal/schedule"
)

type fakeSched struct {
	task string
	in   time.Duration
}

func (f *fakeSched) Schedule(_ context.Context, task string, in time.Duration) (schedule.Job, error) {
	f.task, f.in = task, in
	return schedule.Job{ID: "sch-1", Task: task, Status: schedule.Pending, DueAt: time.Date(2026, 12, 16, 18, 5, 0, 0, time.UTC)}, nil
}

func (f *fakeSched) List() []schedule.Job {
	return []schedule.Job{{ID: "sch-1", Task: f.task, Status: schedule.Done, Result: "all good"}}
}

func TestScheduleTaskTool(t *testing.T) {
	model := &fakeLLM{resps: []llm.Response{
		{Calls: []llm.ToolCall{{ID: "1", Name: "schedule_task", Args: map[string]any{"task": "cluster report", "in_minutes": float64(5)}}}},
		{Text: "Booked sch-1, the report comes at 18:05."},
	}}
	sched := &fakeSched{}
	e := &Engine{LLM: model, Tools: &fakeTools{}, Scheduler: sched}
	var text string
	err := e.Run(context.Background(), []Message{{Role: "user", Text: "cluster report in 5 min"}}, func(ev Event) {
		if ev.Type == "text" {
			text += ev.Text
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if sched.task != "cluster report" || sched.in != 5*time.Minute {
		t.Fatalf("booked %q in %s", sched.task, sched.in)
	}
	res := model.reqs[1].Turns[len(model.reqs[1].Turns)-1].Results[0].Response
	if res["id"] != "sch-1" || res["booked"] != true {
		t.Fatalf("tool result = %v", res)
	}
	if !strings.Contains(text, "sch-1") {
		t.Fatalf("answer = %q", text)
	}
	names := ""
	for _, d := range model.reqs[0].Tools {
		names += d.Name + ","
	}
	if !strings.Contains(names, "schedule_task,list_scheduled,") {
		t.Fatalf("tools offered = %s", names)
	}
}

func TestScheduleTaskValidatesDelay(t *testing.T) {
	e := &Engine{Scheduler: &fakeSched{}}
	out := e.CallTool(context.Background(), "schedule_task", map[string]any{"task": "x", "in_minutes": float64(0)})
	if _, ok := out["error"]; !ok {
		t.Fatalf("in_minutes=0 accepted: %v", out)
	}
	out = e.CallTool(context.Background(), "list_scheduled", map[string]any{"status": "done"})
	if out["total"] != 1 {
		t.Fatalf("list = %v", out)
	}
}

// Task actors get an engine without a scheduler: no recursive bookings.
func TestNoSchedulerNoTools(t *testing.T) {
	e := &Engine{Tools: &fakeTools{}}
	for _, d := range e.ToolDecls() {
		if d.Name == "schedule_task" || d.Name == "list_scheduled" {
			t.Fatalf("%s offered without a scheduler", d.Name)
		}
	}
}
