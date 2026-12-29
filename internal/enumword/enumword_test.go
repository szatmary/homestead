package enumword

import (
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestWords(t *testing.T) {
	if got := Of(pb.WorkloadState_WORKLOAD_STATE_NO_REPORT); got != "no_report" {
		t.Errorf("Of = %q", got)
	}
	if got := Plain(pb.WorkloadState_WORKLOAD_STATE_NO_REPORT); got != "no report" {
		t.Errorf("Plain = %q", got)
	}
	if got, err := Parse[pb.Priority]("Normal"); got != pb.Priority_PRIORITY_NORMAL || err != nil {
		t.Errorf("Parse = %v, %v", got, err)
	}
	for _, s := range []string{"unspecified", "often", ""} {
		if _, err := Parse[pb.Priority](s); err == nil || err.Error() != "want one of never, prefer, normal, avoid" {
			t.Errorf("Parse(%q) = %v", s, err)
		}
	}
}
