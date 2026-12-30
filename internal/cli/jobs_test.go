package cli

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubJobs is a JobsService that lists listed, and records each call; all
// answer err when it is set.
type stubJobs struct {
	pbconnect.UnimplementedJobsServiceHandler
	calls  *calls
	listed []*pb.Job
	err    error
}

var nextRunAt = timestamppb.New(time.Date(2026, 5, 2, 4, 0, 0, 0, time.UTC))

func (s stubJobs) List(context.Context, *pb.JobsServiceListRequest) (*pb.JobsServiceListResponse, error) {
	s.calls.add("List")
	return &pb.JobsServiceListResponse{Jobs: s.listed}, s.err
}

func (s stubJobs) Set(_ context.Context, req *pb.JobsServiceSetRequest) (*pb.JobsServiceSetResponse, error) {
	s.calls.add("Set " + req.GetName() + " [" + req.GetSchedule() + "] " + req.GetZone() + " " + req.GetProcedure() + " " + req.GetRequest())
	return &pb.JobsServiceSetResponse{Job: &pb.Job{Name: req.GetName(), NextRun: nextRunAt}}, s.err
}

func (s stubJobs) Remove(_ context.Context, req *pb.JobsServiceRemoveRequest) (*pb.JobsServiceRemoveResponse, error) {
	s.calls.add("Remove " + req.GetName())
	return &pb.JobsServiceRemoveResponse{}, s.err
}

func (s stubJobs) Pause(_ context.Context, req *pb.JobsServicePauseRequest) (*pb.JobsServicePauseResponse, error) {
	s.calls.add("Pause " + req.GetName())
	return &pb.JobsServicePauseResponse{Job: &pb.Job{Name: req.GetName(), Paused: true}}, s.err
}

func (s stubJobs) Resume(_ context.Context, req *pb.JobsServiceResumeRequest) (*pb.JobsServiceResumeResponse, error) {
	s.calls.add("Resume " + req.GetName())
	return &pb.JobsServiceResumeResponse{Job: &pb.Job{Name: req.GetName(), NextRun: nextRunAt}}, s.err
}

func (s stubJobs) Run(_ context.Context, req *pb.JobsServiceRunRequest) (*pb.JobsServiceRunResponse, error) {
	s.calls.add("Run " + req.GetName())
	return &pb.JobsServiceRunResponse{Job: &pb.Job{Name: req.GetName()}}, s.err
}

// jobsUser is a user logged in to a stub node that serves s, on a machine
// whose TZ is tz, unless it is "unset", and whose /etc/localtime links to
// localtime, unless it is "".
func jobsUser(t *testing.T, s stubJobs, tz, localtime string) (*user, *calls) {
	t.Helper()
	node := newStubNode(t, func(rpc *connect.Server, c *calls) {
		s.calls = c
		pbconnect.RegisterJobsServiceHandler(rpc, s)
	})
	u := userOn(t, t.TempDir())
	node.loggedIn(t, u, stubToken, stubTokenID)
	u.env.LookupEnv = func(key string) (string, bool) {
		return tz, key == "TZ" && tz != "unset"
	}
	files := fstest.MapFS{}
	if localtime != "" {
		files["etc/localtime"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(localtime)}
	}
	u.env.FS = files
	return u, node.calls
}

func TestJobList(t *testing.T) {
	due := timestamppb.New(time.Date(2026, 5, 1, 4, 0, 0, 0, time.UTC))
	u, _ := jobsUser(t, stubJobs{listed: []*pb.Job{
		{Name: "check-images", Schedule: "0 4 * * *", Zone: "Europe/Paris", Procedure: "ImagesService/Check", NextRun: nextRunAt,
			LastRun: &pb.JobRun{Due: due, Started: due, Finished: due, Result: pb.JobRun_RESULT_DONE, Detail: "3 image updates"}},
		{Name: "nightly", Schedule: "0 1 * * *", Zone: "UTC", Procedure: "WorkloadsService/Restart", Request: `{"name":"app1"}`, Paused: true,
			LastRun: &pb.JobRun{Due: due, Result: pb.JobRun_RESULT_MISSED}},
		{Name: "rare", Schedule: "0 0 29 2 *", Zone: "UTC", Procedure: "ImagesService/Check"},
	}}, "UTC", "")
	out := u.succeeds(t, "", "job", "list").stdout
	wantIn(t, "job list", out,
		"NAME", "SCHEDULE", "ZONE", "CALL", "NEXT", "LAST",
		"check-images", "0 4 * * *", "Europe/Paris", "ImagesService/Check", localTime(nextRunAt.AsTime()),
		"done "+localTime(due.AsTime())+" (3 image updates)",
		`WorkloadsService/Restart {"name":"app1"}`, "paused", "missed "+localTime(due.AsTime()),
		"never")
	u, _ = jobsUser(t, stubJobs{}, "UTC", "")
	if r := u.succeeds(t, "", "job", "list"); r.stdout != "No jobs.\n" {
		t.Errorf("job list of none = %v", r)
	}
}

// job set takes its zone from --zone, else TZ, else /etc/localtime, and the
// procedure in its short form.
func TestJobSet(t *testing.T) {
	for _, tc := range []struct {
		name, tz, localtime string
		args                []string
		want                string
	}{
		{"--zone", "unset", "", []string{"--zone", "Europe/Paris", "images/check"}, "Set j [0 4 * * *] Europe/Paris ImagesService/Check "},
		{"TZ", "Europe/Paris", "/usr/share/zoneinfo/America/Chicago", []string{"Images/CHECK"}, "Set j [0 4 * * *] Europe/Paris ImagesService/Check "},
		{"TZ with a colon", ":America/Chicago", "", []string{"ImagesService/Check"}, "Set j [0 4 * * *] America/Chicago ImagesService/Check "},
		{"TZ a file", "/usr/share/zoneinfo/Europe/Paris", "", []string{"images/check"}, "Set j [0 4 * * *] Europe/Paris ImagesService/Check "},
		{"localtime", "unset", "/var/db/timezone/zoneinfo/America/Chicago", []string{"workloads/restart", `{"name":"app1"}`}, `Set j [0 4 * * *] America/Chicago WorkloadsService/Restart {"name":"app1"}`},
		{"a relative link", "unset", "../usr/share/zoneinfo/Asia/Kolkata", []string{"recipes/deploy"}, "Set j [0 4 * * *] Asia/Kolkata RecipesService/Deploy "},
	} {
		u, calls := jobsUser(t, stubJobs{}, tc.tz, tc.localtime)
		r := u.succeeds(t, "", append([]string{"job", "set", "j", "--at", "0 4 * * *"}, tc.args...)...)
		if calls.String() != tc.want {
			t.Errorf("%s: calls = %q, want %q", tc.name, calls, tc.want)
		}
		wantIn(t, tc.name, r.stdout, "Job j is set.", localTime(nextRunAt.AsTime()))
	}
}

// With no zone to be found, job set refuses, and sends nothing: it never
// takes UTC.
func TestJobSetRefusesNoZone(t *testing.T) {
	for _, tc := range []struct{ name, tz, localtime string }{
		{"nothing", "unset", ""},
		{"an empty TZ", "", "/usr/share/zoneinfo/Europe/Paris"},
		{"a TZ rule", "EST5EDT,M3.2.0,M11.1.0", "/usr/share/zoneinfo/Europe/Paris"},
		{"Local", "Local", ""},
		{"a link elsewhere", "unset", "/etc/some/file"},
	} {
		u, calls := jobsUser(t, stubJobs{}, tc.tz, tc.localtime)
		r := u.run("", "job", "set", "j", "--at", "0 4 * * *", "images/check")
		if r.code != 1 || calls.String() != "" {
			t.Errorf("%s: %v, calls %q; want a refusal and no call", tc.name, r, calls)
		}
		wantIn(t, tc.name, r.stderr, "pass --zone")
	}
}

func TestJobSetUsage(t *testing.T) {
	u, calls := jobsUser(t, stubJobs{}, "UTC", "")
	for _, args := range [][]string{
		{"j", "--at", "0 4 * * *"},
		{"j", "images/check"},
		{"--at", "0 4 * * *"},
		{"j", "--at", "0 4 * * *", "images/nothing"},
		{"j", "--at", "0 4 * * *", "check"},
		{"j", "--at", "0 4 * * *", "images/check", "{}", "more"},
	} {
		if r := u.run("", append([]string{"job", "set"}, args...)...); r.code != 2 {
			t.Errorf("job set %v = %v, want a usage error", args, r)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q", calls)
	}
}

func TestJobChanges(t *testing.T) {
	u, calls := jobsUser(t, stubJobs{}, "UTC", "")
	for _, tc := range []struct{ command, want string }{
		{"rm", "Job j is removed.\n"},
		{"pause", "Job j is paused.\n"},
		{"resume", "Job j is resumed. Next run " + localTime(nextRunAt.AsTime()) + ".\n"},
		{"run", "Job j has begun.\n"},
	} {
		if r := u.succeeds(t, "", "job", tc.command, "j"); r.stdout != tc.want {
			t.Errorf("job %s = %q, want %q", tc.command, r.stdout, tc.want)
		}
	}
	if want := "Remove j, Pause j, Resume j, Run j"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	u, _ = jobsUser(t, stubJobs{err: connect.NewError(connect.CodeFailedPrecondition, "running")}, "UTC", "")
	if r := u.run("", "job", "run", "j"); r.code != 1 || r.stderr != "homestead: job j is running already\n" {
		t.Errorf("job run of a running job = %v", r)
	}
	u, _ = jobsUser(t, stubJobs{err: connect.NewError(connect.CodeNotFound, `there is no job "j"`)}, "UTC", "")
	if r := u.run("", "job", "rm", "j"); r.code != 1 || r.stderr != "homestead: there is no job \"j\"\n" {
		t.Errorf("job rm of no job = %v", r)
	}
}

// The job commands against a real node: the short procedure form is one the
// cluster takes, and what it says of a job prints.
func TestJobsOnACluster(t *testing.T) {
	c := newCluster(t, noGPU)
	c.admin.succeeds(t, "", "job", "set", "check-images", "--at", "0 4 * * *", "--zone", "Europe/Paris", "images/check")
	wantIn(t, "job list", c.admin.succeeds(t, "", "job", "list").stdout, "check-images", "0 4 * * *", "Europe/Paris", "ImagesService/Check")
	c.admin.succeeds(t, "", "job", "pause", "check-images")
	wantIn(t, "job list of a paused job", c.admin.succeeds(t, "", "job", "list").stdout, "paused")
	c.admin.succeeds(t, "", "job", "rm", "check-images")
	if r := c.admin.succeeds(t, "", "job", "list"); r.stdout != "No jobs.\n" {
		t.Errorf("job list after rm = %v", r)
	}
}
