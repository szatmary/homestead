package records

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/schedule"
	"github.com/szatmary/homestead/internal/store"
)

// maxJobRecordBytes is the most bytes a job record's value may hold: its
// schedule, zone, procedure and the request it keeps in the clear, which is a
// small message, with room for the record's other fields.
const maxJobRecordBytes = 16 << 10

// maxJobNameLength is the most characters a job's name may hold: a DNS label's.
const maxJobNameLength = 63

// Job is a live job record, with the name it is stored under.
type Job struct {
	Name string
	Rec  *pb.JobRecord
}

// Jobs returns every live job record, sorted by name. A record that Check
// refuses is an error naming it.
func Jobs(s *store.Store) ([]Job, error) {
	return checkedList(s, store.KindJob, checkedJob)
}

// JobNamed returns the live job record stored under name; ok is false if there
// is none. A record that Check refuses is an error naming it.
func JobNamed(s *store.Store, name string) (Job, bool, error) {
	return checkedGet(s, jobKey(name), checkedJob)
}

// Record returns j as a record ready to write.
func (j Job) Record() (store.Record, error) {
	value, err := proto.Marshal(j.Rec)
	if err != nil {
		return store.Record{}, fmt.Errorf("encode job record %q: %w", j.Name, err)
	}
	return store.Record{Key: jobKey(j.Name), Value: value}, nil
}

func jobKey(name string) store.Key { return store.Key{Kind: store.KindJob, ID: name} }

// CheckJobName returns an error unless name may name a job: the DNS-label rule,
// as a container's name follows, so a job's name is one a command, a URL and a
// file can carry. An error wraps ErrInvalidName, and says what is wrong.
func CheckJobName(name string) error {
	if name == "" || len(name) > maxJobNameLength {
		return fmt.Errorf("%w: a job's name %q must be 1 to %d characters", ErrInvalidName, name, maxJobNameLength)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return fmt.Errorf("%w: a job's name %q may hold only lowercase letters, digits and -", ErrInvalidName, name)
		}
	}
	if name[0] == '-' || name[len(name)-1] == '-' {
		return fmt.Errorf("%w: a job's name %q must start and end with a letter or digit", ErrInvalidName, name)
	}
	return nil
}

// Zone returns the location of the IANA time zone name, the one a job's
// schedule is read in. It refuses what checkZoneName refuses, and a name it
// can't load.
func Zone(name string) (*time.Location, error) {
	if err := checkZoneName(name); err != nil {
		return nil, err
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("zone %q: %w", name, err)
	}
	return zone, nil
}

// checkZoneName refuses an empty name, and "Local" and "localtime", which would
// mean the zone of whichever node reads the schedule: Go takes "Local" so, and
// a system's zone files may link "localtime" to the machine's own zone.
func checkZoneName(name string) error {
	if name == "" || name == "Local" || name == "localtime" {
		return errors.New(`zone: name an IANA time zone, as "America/Los_Angeles"`)
	}
	return nil
}

// checkedJob decodes r, a live job record, and returns it if it passes Check.
func checkedJob(r store.Record) (Job, error) {
	if err := checkEncodedSize(r, maxJobRecordBytes); err != nil {
		return Job{}, err
	}
	rec := &pb.JobRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return Job{}, fmt.Errorf("decode job record %q: %w", r.Key.ID, err)
	}
	if err := checkJob(r.Key.ID, rec); err != nil {
		return Job{}, fmt.Errorf("records: job record %q: %w", r.Key.ID, err)
	}
	return Job{Name: r.Key.ID, Rec: rec}, nil
}

// checkJob applies Check's rules of job records to rec, stored under name: its
// name follows CheckJobName; its schedule is cron's five fields; its zone is
// one checkZoneName accepts (whether it loads depends on a node's zone tables,
// and Check must answer alike on every node, so the leader skips a job whose
// zone it can't load); it names a procedure; it carries the times it was
// created and changed; and its last run, if it has one, has a result and a due time, and
// is finished exactly when its result is not RUNNING or MISSED.
func checkJob(name string, rec *pb.JobRecord) error {
	if err := CheckJobName(name); err != nil {
		return err
	}
	if _, err := schedule.Parse(rec.GetSchedule()); err != nil {
		return fmt.Errorf("schedule: %w", err)
	}
	if err := checkZoneName(rec.GetZone()); err != nil {
		return err
	}
	if rec.GetProcedure() == "" {
		return errors.New("it names no procedure")
	}
	if err := checkTime("created time", rec.GetCreated()); err != nil {
		return err
	}
	if err := checkTime("changed time", rec.GetChanged()); err != nil {
		return err
	}
	return checkJobRun(rec.GetLastRun())
}

// checkJobRun applies Check's rules of a job's last run to run, which may be
// nil when the job has not run.
func checkJobRun(run *pb.JobRun) error {
	if run == nil {
		return nil
	}
	if err := checkTime("the last run's due time", run.GetDue()); err != nil {
		return err
	}
	switch run.GetResult() {
	case pb.JobRun_RESULT_RUNNING:
		return checkTime("the last run's start time", run.GetStarted())
	case pb.JobRun_RESULT_DONE, pb.JobRun_RESULT_FAILED:
		if err := checkTime("the last run's start time", run.GetStarted()); err != nil {
			return err
		}
		return checkTime("the last run's finish time", run.GetFinished())
	case pb.JobRun_RESULT_MISSED:
		return nil
	case pb.JobRun_RESULT_INTERRUPTED:
		return checkTime("the last run's start time", run.GetStarted())
	}
	return fmt.Errorf("its last run has no result")
}
