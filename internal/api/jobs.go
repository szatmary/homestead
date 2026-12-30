package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/schedule"
	"github.com/szatmary/homestead/internal/store"
)

// lateLimit is how late a scheduled time may run: a run begun within it of its
// due time runs, and one past it counts MISSED. No leader for longer, and the
// job skips to its next time.
const lateLimit = time.Hour

// jobProcedure is one procedure a job may call: how to build its request and
// response, and how to say in a word what the call did, for the run's detail.
type jobProcedure struct {
	request  func() proto.Message
	response func() proto.Message
	// stream is whether the procedure is server-streaming: the call sends its
	// request, reads the first message, which says the work has begun, and ends.
	// Build is the one; the rest are unary.
	stream bool
	// detail is the one-line detail of a run that returned without an error,
	// from the (first) response; nil for a procedure whose runs have none.
	detail func(proto.Message) string
}

// jobProcedures is the allow-list of procedures a job may call, by the short
// name a job's record holds, as "ImagesService/Check". None makes or changes a
// login, token, node or job, and none holds a secret's value in its request,
// which the record keeps in the clear. It is checked when a job is made (Set)
// and again as it runs (the caller).
var jobProcedures = map[string]jobProcedure{
	"ImagesService/Check": {
		request:  func() proto.Message { return &pb.ImagesServiceCheckRequest{} },
		response: func() proto.Message { return &pb.ImagesServiceCheckResponse{} },
		detail:   checkDetail,
	},
	"ImagesService/RemoveOldTags": {
		request:  func() proto.Message { return &pb.ImagesServiceRemoveOldTagsRequest{} },
		response: func() proto.Message { return &pb.ImagesServiceRemoveOldTagsResponse{} },
	},
	"WorkloadsService/UpdateImage": {
		request:  func() proto.Message { return &pb.WorkloadsServiceUpdateImageRequest{} },
		response: func() proto.Message { return &pb.WorkloadsServiceUpdateImageResponse{} },
	},
	"WorkloadsService/GoBack": {
		request:  func() proto.Message { return &pb.WorkloadsServiceGoBackRequest{} },
		response: func() proto.Message { return &pb.WorkloadsServiceGoBackResponse{} },
	},
	"WorkloadsService/Restart": {
		request:  func() proto.Message { return &pb.WorkloadsServiceRestartRequest{} },
		response: func() proto.Message { return &pb.WorkloadsServiceRestartResponse{} },
	},
	"WorkloadsService/Stop": {
		request:  func() proto.Message { return &pb.WorkloadsServiceStopRequest{} },
		response: func() proto.Message { return &pb.WorkloadsServiceStopResponse{} },
	},
	"WorkloadsService/Start": {
		request:  func() proto.Message { return &pb.WorkloadsServiceStartRequest{} },
		response: func() proto.Message { return &pb.WorkloadsServiceStartResponse{} },
	},
	"RecipesService/Build": {
		request:  func() proto.Message { return &pb.RecipesServiceBuildRequest{} },
		response: func() proto.Message { return &pb.BuildEvent{} },
		stream:   true, // a build is queued on the first message, and goes on without its caller
	},
	"RecipesService/Deploy": {
		request:  func() proto.Message { return &pb.RecipesServiceDeployRequest{} },
		response: func() proto.Message { return &pb.RecipesServiceDeployResponse{} },
	},
}

// checkDetail is the detail of a check that found updates: the number of
// containers with a newer image, in words.
func checkDetail(res proto.Message) string {
	n := 0
	for _, c := range res.(*pb.ImagesServiceCheckResponse).GetChecks() {
		if c.GetState() == pb.ImageCheck_STATE_UPDATE_AVAILABLE {
			n++
		}
	}
	switch n {
	case 0:
		return "no image updates"
	case 1:
		return "1 image update"
	default:
		return fmt.Sprintf("%d image updates", n)
	}
}

// Jobs runs the cluster's scheduled jobs on the leader: on the earliest due
// time it wakes and makes the job's call, as the cluster itself, through the
// API's own handler path (setCaller). It writes the start of each run before
// the call, keeps only the last run, and marks a run a leader change cut off
// INTERRUPTED (settle). The node runs Run beside the API, which JobsService
// shares one with.
type Jobs struct {
	Node   Node
	Errors Errors
	Log    *slog.Logger

	// call makes the job's call in this process, as the cluster itself, and
	// returns the run's detail. Mount sets it, once the public API's handler
	// is built.
	call func(ctx context.Context, procedure, request string) (detail string, err error)

	mu      sync.Mutex
	running map[string]bool // the jobs with a run under way on this node
}

// setCaller gives j the way to make a job's call in this process: through
// forwarded, the public API behind Forwarder, as the cluster itself
// (newClusterCalls), checking the procedure against the allow-list again as it
// runs.
func (j *Jobs) setCaller(forwarded http.Handler, log *slog.Logger) {
	client := connect.NewClient(connecthttp.NewTransport(inProcess{}, "http://homestead"))
	j.call = func(ctx context.Context, procedure, request string) (string, error) {
		p, ok := jobProcedures[procedure]
		if !ok {
			return "", fmt.Errorf("api: %q is not a procedure a job may call", procedure)
		}
		req := p.request()
		if request != "" {
			if err := protojson.Unmarshal([]byte(request), req); err != nil {
				return "", fmt.Errorf("api: the job's request is not %s's: %w", procedure, err)
			}
		}
		res := p.response()
		calls := newClusterCalls(forwarded, log)
		defer calls.end()
		cctx := withCalls(ctx, calls)
		if p.stream {
			if err := callStream(cctx, client, procedure, req, res); err != nil {
				return "", err
			}
		} else {
			spec := connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/homestead.v1." + procedure}
			if err := client.CallUnary(cctx, spec, req, res); err != nil {
				return "", err
			}
		}
		if p.detail != nil {
			return p.detail(res), nil
		}
		return "", nil
	}
}

// callStream makes the server-streaming call procedure, reads its first
// message into res, and ends: the work has begun, and goes on without its
// caller (Build). A stream that ends with no message is no error.
func callStream(ctx context.Context, client *connect.Client, procedure string, req, res proto.Message) error {
	spec := connect.Spec{StreamType: connect.StreamTypeServer, Procedure: "/homestead.v1." + procedure}
	stream, err := client.CallServerStream(ctx, spec, req)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := stream.Receive(res); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Run keeps the cluster's jobs running while this node leads, until ctx ends.
// It sleeps until the earliest job's next time, and wakes early when a job
// changes, or when it comes to lead; it does not poll. On coming to lead it
// settles the runs an earlier leader left (settle). It needs the caller
// (setCaller).
func (j *Jobs) Run(ctx context.Context) error {
	failures := failurelog.New[struct{}](j.Log, slog.LevelError, "")
	stored, unsubscribe := j.Node.Store().Subscribe()
	defer unsubscribe()
	tick := j.Node.Clock().NewTicker(membership.Interval)
	defer tick.Stop()
	settled := false            // this node leads, and the runs it found are settled
	var wait <-chan time.Time   // fires at the earliest job's next time
	for {
		switch {
		case !j.Node.IsLeader():
			settled, wait = false, nil
		case !settled:
			if err := j.settle(); err != nil {
				failures.Failed(struct{}{}, "the scheduled jobs can't be settled", err)
			} else {
				settled = true
				failures.Recovered(struct{}{}, "the scheduled jobs run again")
				wait = j.rescan(failures)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wait:
			wait = j.rescan(failures)
		case r, ok := <-stored:
			if !ok {
				return errStoreClosed
			}
			if settled && j.Node.IsLeader() && r.Key.Kind == store.KindJob {
				wait = j.rescan(failures)
			}
		case <-tick.C():
			// Only to notice that this node has come to lead, or stopped: the
			// loop re-reads it. A quiet tick while settled does nothing, so the
			// runner does not poll.
		}
	}
}

// rescan runs every due job and returns a channel that fires at the earliest
// job's next time, or nil if none comes. A scan that fails is logged to
// failures, and returns nil: a job change or a change of the lead scans again.
func (j *Jobs) rescan(failures *failurelog.Log[struct{}]) <-chan time.Time {
	next, err := j.scan()
	if err != nil {
		failures.Failed(struct{}{}, "the scheduled jobs can't be run", err)
		return nil
	}
	failures.Recovered(struct{}{}, "the scheduled jobs run again")
	if next.IsZero() {
		return nil
	}
	d := next.Sub(j.Node.Clock().Now())
	if d < 0 {
		d = 0
	}
	return j.Node.Clock().After(d)
}

// scan runs the one job of each that is due now, and returns the earliest time
// any job is next due, zero if none comes within eight years. A job due now is
// run if it is within lateLimit of its due time, and otherwise counts MISSED;
// either way it skips to its next time, so no job runs twice for one time.
func (j *Jobs) scan() (time.Time, error) {
	jobs, err := records.Jobs(j.Node.Store())
	if err != nil {
		return time.Time{}, err
	}
	now := j.Node.Clock().Now()
	var earliest time.Time
	for _, job := range jobs {
		if job.Rec.GetPaused() {
			continue
		}
		due, hasDue, next, hasNext, err := occurrences(job, now)
		if err != nil {
			// A stored schedule or zone the build can't read: Set guards against
			// it, so this is a record from elsewhere. Skip it, and say so.
			j.Log.Error("a job's schedule can't be read", "job", job.Name, "err", err)
			continue
		}
		if hasDue && j.begin(job.Name) {
			if now.Sub(due) <= lateLimit {
				j.run(job, due, now)
			} else {
				j.missed(job, due)
				j.finish(job.Name)
			}
		}
		if hasNext && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
	}
	return earliest, nil
}

// occurrences reads job's schedule and returns the most recent of its times in
// (baseline, now], if there is one, and its next time after now, if one comes
// within eight years. The baseline is when the job was last made or changed, or
// its last run's due time if that is later: a time at or before it has run,
// been missed, or is a time the job was not yet made for.
func occurrences(job records.Job, now time.Time) (due time.Time, hasDue bool, next time.Time, hasNext bool, err error) {
	sched, err := schedule.Parse(job.Rec.GetSchedule())
	if err != nil {
		return time.Time{}, false, time.Time{}, false, err
	}
	zone, err := time.LoadLocation(job.Rec.GetZone())
	if err != nil {
		return time.Time{}, false, time.Time{}, false, err
	}
	baseline := job.Rec.GetChanged().AsTime()
	if last := job.Rec.GetLastRun(); last != nil && last.GetDue().AsTime().After(baseline) {
		baseline = last.GetDue().AsTime()
	}
	t, ok := sched.Next(baseline, zone)
	for ok && !t.After(now) {
		due, hasDue = t, true
		t, ok = sched.Next(t, zone)
	}
	return due, hasDue, t, ok, nil
}

// run writes the start of a run of job for the time due, now, and then, as long
// as this node leads, makes the call and writes the result. It is called with
// the job reserved (begin), and releases it (finish) when the run ends. A run a
// leader change cuts off keeps its RUNNING record, which the next leader
// settles INTERRUPTED, and does not run again.
func (j *Jobs) run(job records.Job, due, now time.Time) {
	if err := j.writeRun(job.Name, &pb.JobRun{Due: timestamppb.New(due), Started: timestamppb.New(now), Result: pb.JobRun_RESULT_RUNNING}); err != nil {
		j.finish(job.Name)
		if !j.notLeading(err) {
			j.Log.Error("a job's run can't be begun", "job", job.Name, "err", err)
		}
		return
	}
	procedure, request := job.Rec.GetProcedure(), job.Rec.GetRequest()
	if err := j.Node.WhileLeading(func(ctx context.Context) {
		defer j.finish(job.Name)
		detail, callErr := j.call(ctx, procedure, request)
		if ctx.Err() != nil {
			return // a leader change cut it off: the next leader settles it
		}
		run := &pb.JobRun{Due: timestamppb.New(due), Started: timestamppb.New(now), Finished: timestamppb.New(j.Node.Clock().Now())}
		if callErr != nil {
			run.Result, run.Detail = pb.JobRun_RESULT_FAILED, records.Text(words(callErr))
		} else {
			run.Result, run.Detail = pb.JobRun_RESULT_DONE, records.Text(detail)
		}
		if err := j.writeRun(job.Name, run); err != nil && !j.notLeading(err) {
			j.Log.Error("a job's result can't be stored", "job", job.Name, "err", err)
		}
	}); err != nil {
		j.finish(job.Name) // not leading now; the RUNNING record will be settled
	}
}

// missed writes a run of job for the time due that no leader ran within
// lateLimit of it.
func (j *Jobs) missed(job records.Job, due time.Time) {
	run := &pb.JobRun{Due: timestamppb.New(due), Result: pb.JobRun_RESULT_MISSED}
	if err := j.writeRun(job.Name, run); err != nil && !j.notLeading(err) {
		j.Log.Error("a job's missed run can't be stored", "job", job.Name, "err", err)
	}
}

// writeRun stores run as the last run of the job name, if the job is still
// there, keeping the rest of its record.
func (j *Jobs) writeRun(name string, run *pb.JobRun) error {
	_, err := j.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		job, ok, err := records.JobNamed(st, name)
		if err != nil || !ok {
			return nil, err // the job is gone: nothing to write
		}
		job.Rec.LastRun = run
		rec, err := job.Record()
		if err != nil {
			return nil, err
		}
		return []store.Record{rec}, nil
	})
	return err
}

// settle marks INTERRUPTED each job whose last run is RUNNING but which this
// node is not running: a run an earlier leader, or a crash, left behind. It
// takes the write lock only when there is one.
func (j *Jobs) settle() error {
	recs, err := j.unsettled(j.Node.Store())
	if err != nil || len(recs) == 0 {
		return err
	}
	_, err = j.Node.WriteRecords(j.unsettled)
	return err
}

// unsettled returns the records settle writes over those in st.
func (j *Jobs) unsettled(st *store.Store) ([]store.Record, error) {
	jobs, err := records.Jobs(st)
	if err != nil {
		return nil, err
	}
	var recs []store.Record
	for _, job := range jobs {
		last := job.Rec.GetLastRun()
		if last.GetResult() != pb.JobRun_RESULT_RUNNING || j.isRunning(job.Name) {
			continue
		}
		last.Result = pb.JobRun_RESULT_INTERRUPTED
		last.Finished = timestamppb.New(j.Node.Clock().Now())
		rec, err := job.Record()
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// runNow makes the job name's call at once, whatever its schedule, and returns
// once the run has begun, with the job as it then stands. It is
// FailedPrecondition "running" if a run of the job is already under way.
func (j *Jobs) runNow(name string) (records.Job, error) {
	job, ok, err := records.JobNamed(j.Node.Store(), name)
	if err != nil {
		return records.Job{}, err
	}
	if !ok {
		return records.Job{}, jobNotFound(name)
	}
	if !j.begin(name) {
		return records.Job{}, connect.NewError(connect.CodeFailedPrecondition, "running")
	}
	now := j.Node.Clock().Now()
	j.run(job, now, now)
	after, _, err := records.JobNamed(j.Node.Store(), name)
	if err != nil {
		return records.Job{}, err
	}
	return after, nil
}

// begin reserves name for one run, until finish; false if a run of it is
// already under way.
func (j *Jobs) begin(name string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running[name] {
		return false
	}
	if j.running == nil {
		j.running = map[string]bool{}
	}
	j.running[name] = true
	return true
}

func (j *Jobs) finish(name string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.running, name)
}

func (j *Jobs) isRunning(name string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running[name]
}

// notLeading reports whether err is a write's on a node that no longer leads,
// which the runner expects as a term ends, and does not log.
func (j *Jobs) notLeading(err error) bool {
	return errors.Is(err, j.Errors.NotLeader) || errors.Is(err, j.Errors.NoLeader)
}

// jobsService is JobsService: it keeps the cluster's jobs, and begins a run
// now on Run. The node runs the Jobs runner beside it.
type jobsService struct {
	node Node
	jobs *Jobs
}

var _ pbconnect.JobsServiceHandler = jobsService{}

func (s jobsService) List(_ context.Context, _ *pb.JobsServiceListRequest) (*pb.JobsServiceListResponse, error) {
	jobs, err := records.Jobs(s.node.Store())
	if err != nil {
		return nil, err
	}
	now := s.node.Clock().Now()
	resp := &pb.JobsServiceListResponse{}
	for _, job := range jobs {
		resp.Jobs = append(resp.Jobs, jobProto(job, now))
	}
	return resp, nil
}

func (s jobsService) Set(_ context.Context, req *pb.JobsServiceSetRequest) (*pb.JobsServiceSetResponse, error) {
	name := req.GetName()
	if err := records.CheckJobName(name); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	sched, err := schedule.Parse(req.GetSchedule())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "schedule: "+err.Error())
	}
	zone, err := loadZone(req.GetZone())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	procedure := req.GetProcedure()
	proc, ok := jobProcedures[procedure]
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("procedure %q is not one a job may call", procedure))
	}
	if r := req.GetRequest(); r != "" {
		if err := protojson.Unmarshal([]byte(r), proc.request()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("request: it is not %s's: %v", procedure, err))
		}
	}
	now := s.node.Clock().Now()
	if _, ok := sched.Next(now, zone); !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "schedule: it never comes")
	}
	var job records.Job
	if _, err := s.node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		created := timestamppb.New(now)
		if existing, ok, err := records.JobNamed(st, name); err != nil {
			return nil, err
		} else if ok {
			created = existing.Rec.GetCreated()
		}
		job = records.Job{Name: name, Rec: &pb.JobRecord{
			Schedule:  req.GetSchedule(),
			Zone:      req.GetZone(),
			Procedure: procedure,
			Request:   req.GetRequest(),
			Created:   created,
			Changed:   timestamppb.New(now),
		}}
		rec, err := job.Record()
		if err != nil {
			return nil, err
		}
		return []store.Record{rec}, nil
	}); err != nil {
		return nil, err
	}
	return &pb.JobsServiceSetResponse{Job: jobProto(job, now)}, nil
}

func (s jobsService) Remove(_ context.Context, req *pb.JobsServiceRemoveRequest) (*pb.JobsServiceRemoveResponse, error) {
	name := req.GetName()
	err := s.node.DeleteIf(store.Key{Kind: store.KindJob, ID: name}, func(_ store.Record, ok bool) error {
		if !ok {
			return jobNotFound(name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.JobsServiceRemoveResponse{}, nil
}

func (s jobsService) Pause(_ context.Context, req *pb.JobsServicePauseRequest) (*pb.JobsServicePauseResponse, error) {
	job, err := s.setPaused(req.GetName(), true)
	if err != nil {
		return nil, err
	}
	return &pb.JobsServicePauseResponse{Job: job}, nil
}

func (s jobsService) Resume(_ context.Context, req *pb.JobsServiceResumeRequest) (*pb.JobsServiceResumeResponse, error) {
	job, err := s.setPaused(req.GetName(), false)
	if err != nil {
		return nil, err
	}
	return &pb.JobsServiceResumeResponse{Job: job}, nil
}

// setPaused sets whether the job name is paused, and returns it. Resuming
// advances the job to its next time, so a time passed while it was paused does
// not run.
func (s jobsService) setPaused(name string, paused bool) (*pb.Job, error) {
	now := s.node.Clock().Now()
	var job records.Job
	if _, err := s.node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		existing, ok, err := records.JobNamed(st, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, jobNotFound(name)
		}
		existing.Rec.Paused = paused
		if !paused {
			existing.Rec.Changed = timestamppb.New(now)
		}
		job = existing
		rec, err := existing.Record()
		if err != nil {
			return nil, err
		}
		return []store.Record{rec}, nil
	}); err != nil {
		return nil, err
	}
	return jobProto(job, now), nil
}

func (s jobsService) Run(_ context.Context, req *pb.JobsServiceRunRequest) (*pb.JobsServiceRunResponse, error) {
	job, err := s.jobs.runNow(req.GetName())
	if err != nil {
		return nil, err
	}
	return &pb.JobsServiceRunResponse{Job: jobProto(job, s.node.Clock().Now())}, nil
}

// jobNotFound is the error of a call that names a job there is none of.
func jobNotFound(name string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Sprintf("there is no job %q", name))
}

// loadZone returns the location of the IANA time zone name, refusing an empty
// name and "Local", which would mean the leader's own zone: a job names the
// zone its schedule is read in.
func loadZone(name string) (*time.Location, error) {
	if name == "" || name == "Local" {
		return nil, fmt.Errorf("zone: name an IANA time zone, as \"America/Los_Angeles\"")
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("zone %q: %v", name, err)
	}
	return zone, nil
}

// jobProto returns job as the API reports it, with its next time at now.
func jobProto(job records.Job, now time.Time) *pb.Job {
	return &pb.Job{
		Name:      job.Name,
		Schedule:  job.Rec.GetSchedule(),
		Zone:      job.Rec.GetZone(),
		Procedure: job.Rec.GetProcedure(),
		Request:   job.Rec.GetRequest(),
		Paused:    job.Rec.GetPaused(),
		Created:   job.Rec.GetCreated(),
		Changed:   job.Rec.GetChanged(),
		LastRun:   job.Rec.GetLastRun(),
		NextRun:   nextRun(job, now),
	}
}

// nextRun returns the job's next time after now, or nil when it is paused, its
// schedule or zone can't be read, or no time comes within eight years.
func nextRun(job records.Job, now time.Time) *timestamppb.Timestamp {
	if job.Rec.GetPaused() {
		return nil
	}
	sched, err := schedule.Parse(job.Rec.GetSchedule())
	if err != nil {
		return nil
	}
	zone, err := time.LoadLocation(job.Rec.GetZone())
	if err != nil {
		return nil
	}
	next, ok := sched.Next(now, zone)
	if !ok {
		return nil
	}
	return timestamppb.New(next)
}
