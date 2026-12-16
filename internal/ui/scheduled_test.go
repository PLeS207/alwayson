package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/triageagent-dev/alwayson/internal/schedule"
)

type fakeScheduled struct{}

func (fakeScheduled) List() []schedule.Job {
	return []schedule.Job{{ID: "sch-1", Task: "cluster report", Status: schedule.Done, Result: "all good"}}
}

func TestScheduledAPI(t *testing.T) {
	srv := httptest.NewServer(Handler(Options{Scheduler: fakeScheduled{}}))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/api/scheduled")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Enabled bool           `json:"enabled"`
		Jobs    []schedule.Job `json:"jobs"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !body.Enabled || len(body.Jobs) != 1 || body.Jobs[0].Result != "all good" {
		t.Fatalf("body = %+v", body)
	}
}
