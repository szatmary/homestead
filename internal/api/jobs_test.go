package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	_ "time/tzdata"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/records"
)

// recordingCaller stands in for the in-process call a job makes: it records
// each call, and may block or fail, to drive the runner's tests.
type recordingCaller struct {
	mu      sync.Mutex
	calls   []string      // "procedure request" of each
	detail  string        // what a call returns
	err     error         // what a call fails with
	gate    chan struct{} // if set, a call blocks until it is closed, or the context ends
	started chan struct{} // if set, closed once (the first call's start)
}

func (c *recordingCaller) call(ctx context.Context, procedure, request string) (string, error) {
	c.mu.Lock()
	c.calls = append(c.calls, procedure+" "+request)
	gate, detail, err := c.gate, c.detail, c.err
	if c.started != nil {
		close(c.started)
		c.started = nil
	}
	c.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return detail, err
}

func (c *recordingCaller) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func newTestJobs(n *fakeNode, call func(context.Context, string, string) (string, error)) *Jobs {
	return &Jobs{Node: n, Errors: Errors{NotLeader: errNotLeading, NoLeader: errNoneLeads}, Log: slog.New(slog.DiscardHandler), call: call}
}

// storeJob writes a job record directly, bypassing Set, so a test can give it
// a baseline and a last run of its own.
func storeJob(t *testing.T, n *fakeNode, name, sched string, changed time.Time, mod func(*pb.JobRecord)) {
	t.Helper()
	rec := &pb.JobRecord{Schedule: sched, Zone: "UTC", Procedure: "ImagesService/Check", Created: timestamppb.New(changed), Changed: timestamppb.New(changed)}
	if mod != nil {
		mod(rec)
	}
	r, err := (records.Job{Name: name, Rec: rec}).Record()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, r.Key, r.Value, false); err != nil {
		t.Fatal(err)
	}
}

func lastRun(t *testing.T, n *fakeNode, name string) *pb.JobRun {
	t.Helper()
	job, ok, err := records.JobNamed(n.st, name)
	if err != nil || !ok {
		t.Fatalf("JobNamed(%q) = %t, %v", name, ok, err)
	}
	return job.Rec.GetLastRun()
}

// A call the cluster makes of itself in this process is authorized as the
// cluster, with no credential, whatever its access; no network call can be it.
func TestClusterCallIsAuthorized(t *testing.T) {
	ctx := withClusterCall(context.Background())
	// A nil auth service shows it is never consulted: the cluster call is
	// allowed before any credential is looked at, whatever the access.
	for _, procedure := range []string{"/homestead.v1.ImagesService/Check", "/homestead.v1.WorkloadsService/Restart", "/homestead.v1.RecipesService/Build"} {
		if err := authorize(ctx, nil, procedure); err != nil {
			t.Errorf("a cluster call of %s = %v, want it allowed", procedure, err)
		}
	}
	// A procedure with no policy is refused, cluster call or not: the policy is
	// missing.
	if err := authorize(ctx, nil, "/homestead.v1.NoService/NoMethod"); err == nil {
		t.Error("a cluster call of a procedure with no policy was allowed")
	}
}

func TestCheckDetail(t *testing.T) {
	check := func(states ...pb.ImageCheck_State) *pb.ImagesServiceCheckResponse {
		r := &pb.ImagesServiceCheckResponse{}
		for _, s := range states {
			r.Checks = append(r.Checks, &pb.ImageCheck{State: s})
		}
		return r
	}
	up, cur := pb.ImageCheck_STATE_UPDATE_AVAILABLE, pb.ImageCheck_STATE_CURRENT
	for want, res := range map[string]*pb.ImagesServiceCheckResponse{
		"no image updates": check(cur, cur),
		"1 image update":   check(up, cur),
		"3 image updates":  check(up, up, cur, up),
	} {
		if got := checkDetail(res); got != want {
			t.Errorf("checkDetail = %q, want %q", got, want)
		}
	}
}

func TestJobsServiceSetErrors(t *testing.T) {
	n := newFakeNode(t)
	s := jobsService{node: n, jobs: newTestJobs(n, (&recordingCaller{}).call)}
	good := &pb.JobsServiceSetRequest{Name: "j", Schedule: "0 4 * * *", Zone: "UTC", Procedure: "ImagesService/Check"}
	with := func(mod func(*pb.JobsServiceSetRequest)) *pb.JobsServiceSetRequest {
		r := &pb.JobsServiceSetRequest{Name: good.Name, Schedule: good.Schedule, Zone: good.Zone, Procedure: good.Procedure}
		mod(r)
		return r
	}
	for name, tc := range map[string]struct {
		req  *pb.JobsServiceSetRequest
		want string
	}{
		"a bad name":                  {with(func(r *pb.JobsServiceSetRequest) { r.Name = "Bad Name" }), "name"},
		"a bad schedule":              {with(func(r *pb.JobsServiceSetRequest) { r.Schedule = "@daily" }), "schedule"},
		"a schedule that never comes": {with(func(r *pb.JobsServiceSetRequest) { r.Schedule = "0 0 31 2 *" }), "schedule"},
		"no zone":                     {with(func(r *pb.JobsServiceSetRequest) { r.Zone = "" }), "zone"},
		"the leader's zone":           {with(func(r *pb.JobsServiceSetRequest) { r.Zone = "Local" }), "zone"},
		"the leader's localtime":      {with(func(r *pb.JobsServiceSetRequest) { r.Zone = "localtime" }), "zone"},
		"an unknown zone":             {with(func(r *pb.JobsServiceSetRequest) { r.Zone = "Mars/Olympus" }), "zone"},
		"a procedure off the list":    {with(func(r *pb.JobsServiceSetRequest) { r.Procedure = "NodesService/Remove" }), "procedure"},
		"a request that doesn't parse": {with(func(r *pb.JobsServiceSetRequest) {
			r.Procedure, r.Request = "WorkloadsService/Restart", `{"nonsense":true}`
		}), "request"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.Set(t.Context(), tc.req)
			wantCode(t, "Set", err, connect.CodeInvalidArgument, tc.want)
		})
	}
}

// A stored zone of "Local" or "localtime" would be the leader's own: neither
// the runner nor the listing reads a schedule in it.
func TestStoredLocalZoneIsNeverRead(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, zone := range []string{"Local", "localtime"} {
		job := records.Job{Name: "j", Rec: &pb.JobRecord{
			Schedule: "0 4 * * *",
			Zone:     zone,
			Changed:  timestamppb.New(now.Add(-48 * time.Hour)),
		}}
		if due, hasDue, _, hasNext, err := occurrences(job, now); err == nil {
			t.Errorf("%s: occurrences = due %v (%t), next %t, no error; want an error", zone, due, hasDue, hasNext)
		}
		if next := nextRun(job, now); next != nil {
			t.Errorf("%s: nextRun = %v; want none", zone, next.AsTime())
		}
	}
}

// A job whose zone this node can't load is skipped: it does not run, and the
// jobs beside it do.
func TestScanSkipsAZoneThatCannotLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{}
		j := newTestJobs(n, caller.call)
		made := n.clk.Now().Add(-90 * time.Second)
		storeJob(t, n, "lost", "* * * * *", made, func(r *pb.JobRecord) { r.Zone = "Nowhere/Nowhere" })
		storeJob(t, n, "plain", "* * * * *", made, nil)
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if caller.count() != 1 || lastRun(t, n, "lost") != nil || lastRun(t, n, "plain") == nil {
			t.Errorf("%d calls, lost's run %v, plain's run %v; want only plain run", caller.count(), lastRun(t, n, "lost"), lastRun(t, n, "plain"))
		}
	})
}

// Set makes a job, with its next run, and replacing one keeps its created time,
// clears its last run and resumes it.
func TestJobsServiceSetMakesAndReplaces(t *testing.T) {
	n := newFakeNode(t)
	s := jobsService{node: n, jobs: newTestJobs(n, (&recordingCaller{}).call)}
	resp, err := s.Set(t.Context(), &pb.JobsServiceSetRequest{Name: "j", Schedule: "0 12 * * *", Zone: "UTC", Procedure: "ImagesService/Check"})
	if err != nil {
		t.Fatal(err)
	}
	job := resp.GetJob()
	if job.GetCreated() == nil || job.GetChanged() == nil {
		t.Fatalf("Set gave %v, want created and changed set", job)
	}
	if want := n.clk.Now().AddDate(0, 0, 1).Truncate(time.Minute); !job.GetNextRun().AsTime().Equal(want) {
		t.Errorf("next run = %v, want %v", job.GetNextRun().AsTime(), want)
	}
	created := job.GetCreated().AsTime()
	// Mark a last run, then replace: the replacement keeps created and clears it.
	storeJob(t, n, "j", "0 12 * * *", n.clk.Now(), func(r *pb.JobRecord) {
		r.Created = timestamppb.New(created)
		r.Paused = true
		r.LastRun = &pb.JobRun{Due: timestamppb.New(created), Result: pb.JobRun_RESULT_DONE, Started: timestamppb.New(created), Finished: timestamppb.New(created)}
	})
	resp, err = s.Set(t.Context(), &pb.JobsServiceSetRequest{Name: "j", Schedule: "30 6 * * *", Zone: "UTC", Procedure: "ImagesService/Check"})
	if err != nil {
		t.Fatal(err)
	}
	job = resp.GetJob()
	if !job.GetCreated().AsTime().Equal(created) {
		t.Errorf("replacing changed created to %v, want it kept at %v", job.GetCreated().AsTime(), created)
	}
	if job.GetLastRun() != nil || job.GetPaused() {
		t.Errorf("replacing left last run %v and paused %t, want neither", job.GetLastRun(), job.GetPaused())
	}
}

func TestJobsServiceRemovePauseResume(t *testing.T) {
	n := newFakeNode(t)
	s := jobsService{node: n, jobs: newTestJobs(n, (&recordingCaller{}).call)}
	for _, call := range []func() error{
		func() error { _, err := s.Remove(t.Context(), &pb.JobsServiceRemoveRequest{Name: "none"}); return err },
		func() error { _, err := s.Pause(t.Context(), &pb.JobsServicePauseRequest{Name: "none"}); return err },
		func() error { _, err := s.Resume(t.Context(), &pb.JobsServiceResumeRequest{Name: "none"}); return err },
	} {
		wantCode(t, "a call that names no job", call(), connect.CodeNotFound, "no job")
	}
	if _, err := s.Set(t.Context(), &pb.JobsServiceSetRequest{Name: "j", Schedule: "0 12 * * *", Zone: "UTC", Procedure: "ImagesService/Check"}); err != nil {
		t.Fatal(err)
	}
	paused, err := s.Pause(t.Context(), &pb.JobsServicePauseRequest{Name: "j"})
	if err != nil || !paused.GetJob().GetPaused() || paused.GetJob().GetNextRun() != nil {
		t.Fatalf("Pause gave %v, %v; want it paused with no next run", paused.GetJob(), err)
	}
	resumed, err := s.Resume(t.Context(), &pb.JobsServiceResumeRequest{Name: "j"})
	if err != nil || resumed.GetJob().GetPaused() || resumed.GetJob().GetNextRun() == nil {
		t.Fatalf("Resume gave %v, %v; want it running with a next run", resumed.GetJob(), err)
	}
	if _, err := s.Remove(t.Context(), &pb.JobsServiceRemoveRequest{Name: "j"}); err != nil {
		t.Fatal(err)
	}
	if list, err := s.List(t.Context(), &pb.JobsServiceListRequest{}); err != nil || len(list.GetJobs()) != 0 {
		t.Fatalf("after Remove, List = %v, %v; want none", list.GetJobs(), err)
	}
}

// scan runs the one due time of a job once, keeps the error of a call that
// fails, and does not run it again for a time already run.
func TestScanRunsDueJobOnceAndKeepsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{err: connect.NewError(connect.CodeFailedPrecondition, "nothing to do")}
		j := newTestJobs(n, caller.call)
		// Every minute, with a baseline 90s before now: the one due time is now.
		storeJob(t, n, "j", "* * * * *", n.clk.Now().Add(-90*time.Second), nil)
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		run := lastRun(t, n, "j")
		if run.GetResult() != pb.JobRun_RESULT_FAILED || run.GetDetail() != "nothing to do" {
			t.Errorf("the run = %v; want FAILED with the error kept", run)
		}
		if !run.GetDue().AsTime().Equal(n.clk.Now()) {
			t.Errorf("the run's due time = %v, want now %v", run.GetDue().AsTime(), n.clk.Now())
		}
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if caller.count() != 1 {
			t.Errorf("the job ran %d times, want once", caller.count())
		}
	})
}

// A due time within an hour runs; one more than an hour late counts MISSED, and
// is not run.
func TestScanLateRunsAndTooLateMissed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		late     time.Duration
		want     pb.JobRun_Result
		ranCalls int
	}{
		{"59 minutes late", 59 * time.Minute, pb.JobRun_RESULT_DONE, 1},
		{"61 minutes late", 61 * time.Minute, pb.JobRun_RESULT_MISSED, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newFakeNode(t)
				caller := &recordingCaller{}
				j := newTestJobs(n, caller.call)
				noon := n.clk.Now().Truncate(24 * time.Hour).Add(12 * time.Hour)
				storeJob(t, n, "j", "0 12 * * *", noon.Add(-time.Hour), nil)
				n.clk.Set(noon.Add(tc.late))
				if _, err := j.scan(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if run := lastRun(t, n, "j"); run.GetResult() != tc.want || !run.GetDue().AsTime().Equal(noon) {
					t.Errorf("the run = %v, want %v for noon", run, tc.want)
				}
				if caller.count() != tc.ranCalls {
					t.Errorf("the job called %d times, want %d", caller.count(), tc.ranCalls)
				}
			})
		})
	}
}

// A paused job does not run, however due.
func TestScanSkipsPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{}
		j := newTestJobs(n, caller.call)
		storeJob(t, n, "j", "* * * * *", n.clk.Now().Add(-90*time.Second), func(r *pb.JobRecord) { r.Paused = true })
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if caller.count() != 0 || lastRun(t, n, "j") != nil {
			t.Errorf("a paused job ran %d times, with run %v", caller.count(), lastRun(t, n, "j"))
		}
	})
}

// A job made on one of its own minutes does not run then: its next run is the
// one after, and scan waits for it.
func TestScanJobMadeAtItsMinuteWaits(t *testing.T) {
	n := newFakeNode(t)
	caller := &recordingCaller{}
	j := newTestJobs(n, caller.call)
	s := jobsService{node: n, jobs: j}
	// now is exactly noon; the schedule is noon daily.
	n.clk.Set(n.clk.Now().Truncate(24 * time.Hour).Add(12 * time.Hour))
	if _, err := s.Set(t.Context(), &pb.JobsServiceSetRequest{Name: "j", Schedule: "0 12 * * *", Zone: "UTC", Procedure: "ImagesService/Check"}); err != nil {
		t.Fatal(err)
	}
	next, err := j.scan()
	if err != nil {
		t.Fatal(err)
	}
	if caller.count() != 0 || lastRun(t, n, "j") != nil {
		t.Errorf("a job made on its own minute ran; want it to wait")
	}
	if want := n.clk.Now().AddDate(0, 0, 1); !next.Equal(want) {
		t.Errorf("the next run = %v, want the day after, %v", next, want)
	}
}

// With the wall clock set back after a run, the job does not run again for the
// time it already ran.
func TestScanWithClockSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{}
		j := newTestJobs(n, caller.call)
		noon := n.clk.Now().Truncate(24 * time.Hour).Add(12 * time.Hour)
		storeJob(t, n, "j", "0 12 * * *", noon.Add(-time.Hour), nil)
		n.clk.Set(noon.Add(30 * time.Minute))
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		n.clk.Set(noon.Add(-30 * time.Minute)) // the clock was fast; set it back
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if caller.count() != 1 {
			t.Errorf("after the clock was set back, the job ran %d times, want once", caller.count())
		}
	})
}

// A run of a job is never started while another is under way, by scan or by
// Run.
func TestNoTwoRunsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{gate: make(chan struct{})}
		j := newTestJobs(n, caller.call)
		storeJob(t, n, "j", "* * * * *", n.clk.Now().Add(-90*time.Second), nil)
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the call is under way, blocked on the gate
		if run := lastRun(t, n, "j"); run.GetResult() != pb.JobRun_RESULT_RUNNING {
			t.Fatalf("the run = %v, want RUNNING", run)
		}
		if _, err := j.scan(); err != nil { // a second scan must not start another
			t.Fatal(err)
		}
		if _, err := j.runNow("j"); err == nil {
			t.Error("Run started a second run while one was under way, want FailedPrecondition")
		} else {
			wantCode(t, "Run while running", err, connect.CodeFailedPrecondition, "running")
		}
		synctest.Wait()
		if caller.count() != 1 {
			t.Errorf("the job ran %d times at once, want one", caller.count())
		}
		close(caller.gate)
		synctest.Wait()
		if lastRun(t, n, "j").GetResult() != pb.JobRun_RESULT_DONE {
			t.Errorf("after the call ended, the run = %v, want DONE", lastRun(t, n, "j"))
		}
	})
}

// A run a leader change cuts off is marked INTERRUPTED by the next leader, and
// not run again.
func TestLeaderChangeInterruptsAndDoesNotRepeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{gate: make(chan struct{})}
		j := newTestJobs(n, caller.call)
		storeJob(t, n, "j", "* * * * *", n.clk.Now().Add(-90*time.Second), nil)
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // under way, blocked
		n.lose()        // a leader change: the call's context ends
		synctest.Wait()
		if run := lastRun(t, n, "j"); run.GetResult() != pb.JobRun_RESULT_RUNNING {
			t.Errorf("a cut-off run = %v, want its RUNNING record left for the next leader", run)
		}
		n.lead() // this node leads anew
		if err := j.settle(); err != nil {
			t.Fatal(err)
		}
		if run := lastRun(t, n, "j"); run.GetResult() != pb.JobRun_RESULT_INTERRUPTED || run.GetFinished() == nil {
			t.Errorf("after settling, the run = %v, want INTERRUPTED and finished", run)
		}
		if _, err := j.scan(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if caller.count() != 1 {
			t.Errorf("the interrupted run was repeated: %d calls, want one", caller.count())
		}
	})
}

// Run makes the call at once and returns the job, whatever its schedule.
func TestRunNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{detail: "no image updates"}
		j := newTestJobs(n, caller.call)
		s := jobsService{node: n, jobs: j}
		if _, err := s.Run(t.Context(), &pb.JobsServiceRunRequest{Name: "none"}); err == nil {
			t.Error("Run of no job succeeded, want NotFound")
		} else {
			wantCode(t, "Run", err, connect.CodeNotFound, "no job")
		}
		// A daily job, whose next scheduled time is far off: Run makes it now.
		storeJob(t, n, "j", "0 12 1 1 *", n.clk.Now(), nil)
		if _, err := s.Run(t.Context(), &pb.JobsServiceRunRequest{Name: "j"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if run := lastRun(t, n, "j"); run.GetResult() != pb.JobRun_RESULT_DONE || run.GetDetail() != "no image updates" {
			t.Errorf("the run = %v, want DONE with the detail kept", run)
		}
		if caller.count() != 1 {
			t.Errorf("Run made %d calls, want one", caller.count())
		}
	})
}

// A job's call goes through the mounted API, as the cluster itself, with no
// credential, and its detail comes from the real answer: the whole in-process
// path, from the runner's call to the service handler. (That the identity is
// allowed once a password is set is TestClusterCallIsAuthorized's.)
func TestJobCallGoesThroughTheMountedAPI(t *testing.T) {
	n := newFakeNode(t)
	a := auth.NewService(openNode{n}, n.clk)
	jobs := newTestJobs(n, nil) // Mount sets its caller
	jobs.call = nil
	errs := Errors{}
	ev := reflect.ValueOf(&errs).Elem()
	for i := range ev.NumField() {
		ev.Field(i).Set(reflect.ValueOf(errors.New("error " + ev.Type().Field(i).Name)))
	}
	errs.NotLeader, errs.NoLeader = errNotLeading, errNoneLeads
	jobs.Errors = errs
	mux := http.NewServeMux()
	Mount(mux, Config{Node: n, Auth: a, ImageUpdates: n.updates, Jobs: jobs, Errors: errs, Log: slog.New(slog.DiscardHandler)})
	if jobs.call == nil {
		t.Fatal("Mount did not give the runner its caller")
	}
	// A check with no containers returns no updates: the one allow-listed
	// procedure this fake node can answer whole.
	storeJob(t, n, "check", "0 12 1 1 *", n.clk.Now(), nil)
	if _, err := jobs.runNow("check"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var run *pb.JobRun
	for time.Now().Before(deadline) {
		if run = lastRun(t, n, "check"); run.GetResult() == pb.JobRun_RESULT_DONE || run.GetResult() == pb.JobRun_RESULT_FAILED {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if run.GetResult() != pb.JobRun_RESULT_DONE || run.GetDetail() != "no image updates" {
		t.Fatalf("the run = %v; want DONE with \"no image updates\": the cluster call must reach Check through the API", run)
	}
}

// Run settles on coming to lead, then runs a job as it is stored due, woken by
// the store, without the clock being advanced.
func TestRunLoopRunsADueJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode(t)
		caller := &recordingCaller{}
		j := newTestJobs(n, caller.call)
		// A RUNNING run left by an earlier leader, for Run to settle.
		storeJob(t, n, "left", "0 12 * * *", n.clk.Now(), func(r *pb.JobRecord) {
			r.LastRun = &pb.JobRun{Due: timestamppb.New(n.clk.Now()), Started: timestamppb.New(n.clk.Now()), Result: pb.JobRun_RESULT_RUNNING}
		})
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() { ended <- j.Run(ctx) }()
		synctest.Wait()
		if lastRun(t, n, "left").GetResult() != pb.JobRun_RESULT_INTERRUPTED {
			t.Errorf("Run did not settle the left-behind run")
		}
		// Store a job that is due now: the store wakes Run.
		storeJob(t, n, "j", "* * * * *", n.clk.Now().Add(-90*time.Second), nil)
		synctest.Wait()
		if run := lastRun(t, n, "j"); run.GetResult() != pb.JobRun_RESULT_DONE {
			t.Errorf("Run did not run the due job: %v", run)
		}
		if caller.count() != 1 {
			t.Errorf("the job ran %d times, want one", caller.count())
		}
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
}

// settle leaves alone a job with no run, and one whose last run is finished;
// it marks only a RUNNING one this node is not running.
func TestSettleOnlyInterruptsRunning(t *testing.T) {
	n := newFakeNode(t)
	j := newTestJobs(n, (&recordingCaller{}).call)
	storeJob(t, n, "done", "0 12 * * *", n.clk.Now(), func(r *pb.JobRecord) {
		r.LastRun = &pb.JobRun{Due: timestamppb.New(n.clk.Now()), Started: timestamppb.New(n.clk.Now()), Finished: timestamppb.New(n.clk.Now()), Result: pb.JobRun_RESULT_DONE}
	})
	storeJob(t, n, "running", "0 12 * * *", n.clk.Now(), func(r *pb.JobRecord) {
		r.LastRun = &pb.JobRun{Due: timestamppb.New(n.clk.Now()), Started: timestamppb.New(n.clk.Now()), Result: pb.JobRun_RESULT_RUNNING}
	})
	writes := n.writesMade()
	if err := j.settle(); err != nil {
		t.Fatal(err)
	}
	if lastRun(t, n, "done").GetResult() != pb.JobRun_RESULT_DONE {
		t.Error("settle changed a finished run")
	}
	if lastRun(t, n, "running").GetResult() != pb.JobRun_RESULT_INTERRUPTED {
		t.Error("settle did not interrupt a running run")
	}
	// A second settle finds nothing to write.
	before := n.writesMade()
	if err := j.settle(); err != nil {
		t.Fatal(err)
	}
	if n.writesMade() != before || before <= writes {
		t.Errorf("settle wrote on the second pass, or not on the first (%d, %d, %d)", writes, before, n.writesMade())
	}
}
