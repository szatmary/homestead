package mcpserver

import (
	"strings"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestListJobs(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	whole, isError, text := s.call(t, "list_jobs", nil)
	if isError {
		t.Fatal(whole)
	}
	want := `{"jobs":[{"name":"check-images","schedule":"0 4 * * *","zone":"Europe/Paris","procedure":"ImagesService/Check","next_run":"2026-01-03T03:00:00Z","last_run":{"result":"done","due":"2026-01-02T03:00:00Z","finished":"2026-01-02T03:00:05Z","detail":"3 image updates"}},` +
		`{"name":"nightly","schedule":"0 1 * * *","zone":"UTC","procedure":"WorkloadsService/Restart","request":"{\"name\":\"app1\"}","paused":true}]}`
	if text != want {
		t.Errorf("list_jobs = %s\nwant %s", text, want)
	}
}

func TestJobWriteTools(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	set := only[*pb.JobsServiceSetRequest](t, c, s, "set_job", map[string]any{"name": "nightly", "schedule": "0 1 * * *", "zone": "UTC", "procedure": "WorkloadsService/Restart", "request": `{"name":"app1"}`})
	if set.GetName() != "nightly" || set.GetSchedule() != "0 1 * * *" || set.GetZone() != "UTC" || set.GetProcedure() != "WorkloadsService/Restart" || set.GetRequest() != `{"name":"app1"}` {
		t.Errorf("set_job asked for %v", set)
	}
	if req := only[*pb.JobsServiceRemoveRequest](t, c, s, "remove_job", writeCalls["remove_job"]); req.GetName() != "check-images" {
		t.Errorf("remove_job asked for %v", req)
	}
	if req := only[*pb.JobsServicePauseRequest](t, c, s, "pause_job", writeCalls["pause_job"]); req.GetName() != "nightly" {
		t.Errorf("pause_job asked for %v", req)
	}
	if req := only[*pb.JobsServiceResumeRequest](t, c, s, "resume_job", writeCalls["resume_job"]); req.GetName() != "nightly" {
		t.Errorf("resume_job asked for %v", req)
	}
	if req := only[*pb.JobsServiceRunRequest](t, c, s, "run_job", writeCalls["run_job"]); req.GetName() != "check-images" {
		t.Errorf("run_job asked for %v", req)
	}
	if got := answer[jobRow](t, s, "pause_job", writeCalls["pause_job"]); !got.Paused || got.NextRun != "" {
		t.Errorf("pause_job = %+v", got)
	}
	if done := answer[doneOut](t, s, "remove_job", writeCalls["remove_job"]).Done; !strings.Contains(done, "check-images") {
		t.Errorf("remove_job says %q", done)
	}
}
