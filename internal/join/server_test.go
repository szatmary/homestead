package join

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The stand-in for pending_since encodes to no fewer bytes than any valid
// timestamp that the reveal could write, so a record that JoinStart checked
// is never too large when the reveal writes it.
func TestSinceStandInIsTheLargestTimestamp(t *testing.T) {
	standIn := proto.Size(timestamppb.New(sinceStandIn))
	for _, at := range []time.Time{
		time.Date(1, time.January, 1, 0, 0, 0, 0, time.UTC),
		time.Date(1969, time.December, 31, 23, 59, 59, 999_999_999, time.UTC),
		time.Date(2026, time.December, 3, 12, 0, 0, 999_999_999, time.UTC),
		time.Date(9999, time.December, 31, 23, 59, 59, 999_999_999, time.UTC),
	} {
		if size := proto.Size(timestamppb.New(at)); size > standIn {
			t.Errorf("pending_since %v encodes to %d bytes, more than the stand-in's %d", at, size, standIn)
		}
	}
}
