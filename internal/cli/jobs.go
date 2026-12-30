package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/printable"
)

// The job commands, which call JobsService: job list, set, rm, pause, resume
// and run.

// listJobs is `homestead job list`: a row for each scheduled job, with when it
// runs next and how its last run went.
func (c *invocation) listJobs(args []string) error {
	if _, err := c.parse("job list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.jobs.List(context.Background(), &pb.JobsServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	if len(resp.GetJobs()) == 0 {
		fmt.Fprintln(c.out, "No jobs.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSCHEDULE\tZONE\tCALL\tNEXT\tLAST")
	for _, job := range resp.GetJobs() {
		call := job.GetProcedure()
		if job.GetRequest() != "" {
			call += " " + job.GetRequest()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			printable.Line(job.GetName()), printable.Line(job.GetSchedule()), printable.Line(job.GetZone()),
			printable.Line(call), nextRunWords(job), lastRunWords(job.GetLastRun()))
	}
	return tw.Flush()
}

// nextRunWords is when job runs next: its time, "paused", or "never", when
// the cluster gives none.
func nextRunWords(job *pb.Job) string {
	switch {
	case job.GetPaused():
		return "paused"
	case job.GetNextRun() == nil:
		return "never"
	}
	return localTime(job.GetNextRun().AsTime())
}

// lastRunWords is how run went, and when: it ended, or, for one that did
// not, it began or was due. "-" for no run.
func lastRunWords(run *pb.JobRun) string {
	if run == nil {
		return "-"
	}
	at := run.GetFinished()
	if at == nil {
		at = run.GetStarted()
	}
	if at == nil {
		at = run.GetDue()
	}
	words := enumword.Plain(run.GetResult()) + " " + localTime(at.AsTime())
	if detail := printable.Line(run.GetDetail()); detail != "" {
		words += " (" + detail + ")"
	}
	return words
}

// setJob is `homestead job set NAME --at SCHEDULE [--zone ZONE] PROCEDURE
// [REQUEST-JSON]`: it makes a job, or replaces it.
func (c *invocation) setJob(args []string) error {
	var at, zone string
	operands, err := parseArgs(c.out, "job set", args, func(flags *flag.FlagSet) {
		flags.StringVar(&at, "at", "", "the schedule, cron's five fields")
		flags.StringVar(&zone, "zone", "", "the time zone the schedule is read in")
	})
	switch {
	case err != nil:
		return err
	case len(operands) < 2:
		return usageError{errors.New("job set needs its NAME and PROCEDURE")}
	case len(operands) > 3:
		return usageError{fmt.Errorf("job set takes NAME, PROCEDURE and REQUEST-JSON, and was given %q too", operands[3])}
	case at == "":
		return usageError{errors.New(`job set needs --at, as --at "0 4 * * *"`)}
	}
	procedure, err := procedureNamed(operands[1])
	if err != nil {
		return err
	}
	req := &pb.JobsServiceSetRequest{Name: operands[0], Schedule: at, Zone: zone, Procedure: procedure}
	if len(operands) == 3 {
		req.Request = operands[2]
	}
	if req.Zone == "" {
		if req.Zone, err = c.machineZone(); err != nil {
			return err
		}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.jobs.Set(context.Background(), req)
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Job %s is set. Next run %s.\n", printable.Line(req.Name), nextRunWords(resp.GetJob()))
	return nil
}

// procedureNamed returns the API's name of the procedure that given names, as
// "ImagesService/Check": the service may be named without "Service", and both
// parts in any case, as images/check. Which of them a job may call is the
// cluster's to say.
func procedureNamed(given string) (string, error) {
	service, method, _ := strings.Cut(given, "/")
	service = strings.TrimSuffix(strings.ToLower(service), "service")
	services := pb.File_homestead_v1_public_proto.Services()
	for i := range services.Len() {
		s := services.Get(i)
		if strings.TrimSuffix(strings.ToLower(string(s.Name())), "service") != service {
			continue
		}
		methods := s.Methods()
		for k := range methods.Len() {
			if m := methods.Get(k); strings.EqualFold(string(m.Name()), method) {
				return string(s.Name()) + "/" + string(m.Name()), nil
			}
		}
	}
	return "", usageError{fmt.Errorf("the API has no procedure %q: name one as images/check", given)}
}

// machineZone returns the IANA name of this machine's time zone: the one TZ
// names, or, with no TZ, the one /etc/localtime links to. When it can't be
// told, it is an error: a job's zone is never assumed.
func (c *invocation) machineZone() (string, error) {
	name, set := c.env.LookupEnv("TZ")
	from := "TZ"
	if set {
		// A leading ":" and a path to a zone's file are how TZ is also
		// written.
		name = strings.TrimPrefix(name, ":")
		if path.IsAbs(name) {
			name = zoneInPath(name)
		}
	} else {
		from = "/etc/localtime"
		target, err := fs.ReadLink(c.env.FS, "etc/localtime")
		if err != nil {
			return "", fmt.Errorf("can't tell this machine's time zone (%w): pass --zone, as --zone Europe/Paris", err)
		}
		name = zoneInPath(target)
	}
	// "" and "Local" load, as UTC and as whatever this process took.
	if name != "" && name != "Local" {
		if _, err := time.LoadLocation(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("can't tell this machine's time zone from %s: pass --zone, as --zone Europe/Paris", from)
}

// zoneInPath returns the zone's name in file, the path of a zone's file, as
// /usr/share/zoneinfo/Europe/Paris; "" if it is no such path.
func zoneInPath(file string) string {
	_, name, _ := strings.Cut(file, "zoneinfo/")
	return name
}

// changeJob runs a job command that takes NAME alone: it calls the cluster
// for the job, and returns what to say.
func (c *invocation) changeJob(command string, args []string, change func(r *remoteCluster, name string) (string, error)) error {
	name, err := c.parse(command, args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	says, err := change(r, name)
	// Run's FailedPrecondition "running": a run of the job is under way.
	if a, ok := answer(err); ok && a.Code() == connect.CodeFailedPrecondition && a.Message() == "running" {
		return fmt.Errorf("job %s is running already", printable.Line(name))
	}
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Job %s %s\n", printable.Line(name), says)
	return nil
}

// removeJob is `homestead job rm NAME`.
func (c *invocation) removeJob(args []string) error {
	return c.changeJob("job rm", args, func(r *remoteCluster, name string) (string, error) {
		_, err := r.jobs.Remove(context.Background(), &pb.JobsServiceRemoveRequest{Name: name})
		return "is removed.", err
	})
}

// pauseJob is `homestead job pause NAME`.
func (c *invocation) pauseJob(args []string) error {
	return c.changeJob("job pause", args, func(r *remoteCluster, name string) (string, error) {
		_, err := r.jobs.Pause(context.Background(), &pb.JobsServicePauseRequest{Name: name})
		return "is paused.", err
	})
}

// resumeJob is `homestead job resume NAME`.
func (c *invocation) resumeJob(args []string) error {
	return c.changeJob("job resume", args, func(r *remoteCluster, name string) (string, error) {
		resp, err := r.jobs.Resume(context.Background(), &pb.JobsServiceResumeRequest{Name: name})
		return "is resumed. Next run " + nextRunWords(resp.GetJob()) + ".", err
	})
}

// runJob is `homestead job run NAME`: it runs the job now.
func (c *invocation) runJob(args []string) error {
	return c.changeJob("job run", args, func(r *remoteCluster, name string) (string, error) {
		_, err := r.jobs.Run(context.Background(), &pb.JobsServiceRunRequest{Name: name})
		return "has begun.", err
	})
}
