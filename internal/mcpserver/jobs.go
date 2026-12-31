package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
)

func (s *server) addJobTools(m *mcp.Server) {
	add(m, reads("list_jobs", "List the scheduled jobs: each a call of the cluster's API that it makes at set times, with when it runs next and how its last run went."), s.listJobs)
}

func (s *server) addJobWriteTools(m *mcp.Server) {
	add(m, writes("set_job", "Make a scheduled job, or replace the one of its name: the cluster then calls the procedure at those times with nobody asking. The procedures a job may call are ImagesService/Check and RemoveOldTags, WorkloadsService/UpdateImage, GoBack, Restart, Stop and Start, RecipesService/Build and Deploy, and UpdatesService/Check and Start. A job runs as the cluster, and its request is stored in the clear. Ask the person first.", hints{destroys: true, again: true, outside: true, person: true}), s.setJob)
	add(m, writes("remove_job", "Delete a scheduled job. What it did stays.", hints{destroys: true, again: true}), s.removeJob)
	add(m, writes("pause_job", "Stop a scheduled job from running, until resume_job. A run under way goes on.", hints{destroys: true, again: true}), s.pauseJob)
	add(m, writes("resume_job", "Let a paused job run again, from its next time: none passed while it was paused runs.", hints{again: true, outside: true}), s.resumeJob)
	add(m, writes("run_job", "Make a scheduled job's call now, whatever its schedule. It returns as the run begins: list_jobs shows how it goes.", hints{destroys: true, outside: true}), s.runJob)
}

type jobRow struct {
	Name      string     `json:"name"`
	Schedule  string     `json:"schedule" jsonschema:"cron's five fields"`
	Zone      string     `json:"zone" jsonschema:"the time zone the schedule is read in"`
	Procedure string     `json:"procedure" jsonschema:"the API procedure it calls"`
	Request   string     `json:"request,omitempty" jsonschema:"the call's request, as JSON"`
	Paused    bool       `json:"paused,omitempty"`
	NextRun   string     `json:"next_run,omitempty" jsonschema:"unset while paused, or if no time comes"`
	LastRun   *jobRunRow `json:"last_run,omitempty"`
}

type jobRunRow struct {
	Result   string `json:"result" jsonschema:"running, done, failed, interrupted by a change of leader, or missed"`
	Due      string `json:"due" jsonschema:"the time it was for"`
	Finished string `json:"finished,omitempty"`
	Detail   string `json:"detail,omitempty" jsonschema:"the error, or a word on what the call did"`
}

func jobRowOf(job *pb.Job) jobRow {
	row := jobRow{
		Name: job.GetName(), Schedule: job.GetSchedule(), Zone: job.GetZone(), Procedure: job.GetProcedure(),
		Request: cleanLine(job.GetRequest()), Paused: job.GetPaused(), NextRun: when(job.GetNextRun()),
	}
	if run := job.GetLastRun(); run != nil {
		row.LastRun = &jobRunRow{Result: enumword.Plain(run.GetResult()), Due: when(run.GetDue()), Finished: when(run.GetFinished()), Detail: cleanLine(run.GetDetail())}
	}
	return row
}

type listJobsOut struct {
	Jobs      []jobRow `json:"jobs"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) listJobs(ctx context.Context, _ struct{}) (listJobsOut, error) {
	resp, err := s.jobs.List(ctx, &pb.JobsServiceListRequest{})
	if err != nil {
		return listJobsOut{}, err
	}
	rows := make([]jobRow, len(resp.GetJobs()))
	for i, job := range resp.GetJobs() {
		rows[i] = jobRowOf(job)
	}
	left := room(resultLimit)
	out := listJobsOut{Jobs: fitFirst(&left, rows)}
	out.Truncated = shortened("first", len(out.Jobs), len(rows), "jobs")
	return out, nil
}

type setJobIn struct {
	Name      string `json:"name" jsonschema:"lowercase letters, digits and -, at most 63 characters"`
	Schedule  string `json:"schedule" jsonschema:"cron's five fields: minute, hour, day of month, month and day of week, as 0 4 * * *"`
	Zone      string `json:"zone" jsonschema:"the IANA time zone the schedule is read in, as Europe/Paris: ask the person if you don't know it"`
	Procedure string `json:"procedure" jsonschema:"as ImagesService/Check"`
	Request   string `json:"request,omitempty" jsonschema:"the procedure's request as JSON, as {\"name\":\"app1\"}; none for an empty one"`
}

func (s *server) setJob(ctx context.Context, in setJobIn) (jobRow, error) {
	resp, err := s.jobs.Set(ctx, &pb.JobsServiceSetRequest{Name: in.Name, Schedule: in.Schedule, Zone: in.Zone, Procedure: in.Procedure, Request: in.Request})
	if err != nil {
		return jobRow{}, err
	}
	return jobRowOf(resp.GetJob()), nil
}

type jobIn struct {
	Name string `json:"name" jsonschema:"the job's name"`
}

func (s *server) removeJob(ctx context.Context, in jobIn) (doneOut, error) {
	if _, err := s.jobs.Remove(ctx, &pb.JobsServiceRemoveRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{Done: "The job " + in.Name + " is removed."}, nil
}

func (s *server) pauseJob(ctx context.Context, in jobIn) (jobRow, error) {
	resp, err := s.jobs.Pause(ctx, &pb.JobsServicePauseRequest{Name: in.Name})
	if err != nil {
		return jobRow{}, err
	}
	return jobRowOf(resp.GetJob()), nil
}

func (s *server) resumeJob(ctx context.Context, in jobIn) (jobRow, error) {
	resp, err := s.jobs.Resume(ctx, &pb.JobsServiceResumeRequest{Name: in.Name})
	if err != nil {
		return jobRow{}, err
	}
	return jobRowOf(resp.GetJob()), nil
}

func (s *server) runJob(ctx context.Context, in jobIn) (jobRow, error) {
	resp, err := s.jobs.Run(ctx, &pb.JobsServiceRunRequest{Name: in.Name})
	if err != nil {
		return jobRow{}, err
	}
	return jobRowOf(resp.GetJob()), nil
}
