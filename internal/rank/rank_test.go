package rank

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

const gib = uint64(1) << 30

func TestTierTable(t *testing.T) {
	tests := []struct {
		name string
		in   TierInput
		want int
	}{
		{"battery beats everything", TierInput{Cores: 16, MemBytes: 64 * gib, Battery: true, Wired: true}, 4},
		{"big wired desktop", TierInput{Cores: 8, MemBytes: 16 * gib, Wired: true}, 1},
		{"big but wireless", TierInput{Cores: 8, MemBytes: 16 * gib}, 2},
		{"modest", TierInput{Cores: 4, MemBytes: 4 * gib}, 2},
		{"few cores", TierInput{Cores: 2, MemBytes: 8 * gib}, 3},
		{"little memory", TierInput{Cores: 8, MemBytes: 2 * gib}, 3},
		{"just under tier 1 memory", TierInput{Cores: 8, MemBytes: 16*gib - 1, Wired: true}, 2},
		{"just under tier 2 memory", TierInput{Cores: 4, MemBytes: 4*gib - 1}, 3},
		{"just under tier 1 cores", TierInput{Cores: 7, MemBytes: 16 * gib, Wired: true}, 2},
		{"just under tier 2 cores", TierInput{Cores: 3, MemBytes: 4 * gib}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Tier(tt.in); got != tt.want {
				t.Errorf("Tier(%+v) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestLessOrder(t *testing.T) {
	low := uuid.UUID{1}
	high := uuid.UUID{2}
	tests := []struct {
		name string
		a, b Rank
		want bool
	}{
		{"priority beats tier", Rank{1, 4, high}, Rank{2, 1, low}, true},
		{"worse priority loses despite tier", Rank{2, 1, low}, Rank{1, 4, high}, false},
		{"tier beats UUID", Rank{2, 1, high}, Rank{2, 2, low}, true},
		{"worse tier loses despite UUID", Rank{2, 2, low}, Rank{2, 1, high}, false},
		{"lower UUID wins", Rank{2, 1, low}, Rank{2, 1, high}, true},
		{"higher UUID loses", Rank{2, 1, high}, Rank{2, 1, low}, false},
		{"equal is not less", Rank{2, 1, low}, Rank{2, 1, low}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Less(tt.b); got != tt.want {
				t.Errorf("%+v.Less(%+v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestDefaultPriority(t *testing.T) {
	tests := []struct {
		name    string
		battery bool
		disk    pb.DiskEncryption
		podman  bool
		want    pb.Priority
	}{
		{"battery and an encrypted disk", true, pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, true, pb.Priority_PRIORITY_NEVER},
		{"an encrypted disk", false, pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, true, pb.Priority_PRIORITY_NORMAL},
		{"an encrypted disk, and no Podman", false, pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, false, pb.Priority_PRIORITY_NEVER},
		{"a disk that is not encrypted", false, pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, true, pb.Priority_PRIORITY_NEVER},
		{"a disk that can't be told", false, pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, true, pb.Priority_PRIORITY_NEVER},
		{"a node too old to report its disk", false, pb.DiskEncryption_DISK_ENCRYPTION_UNSPECIFIED, true, pb.Priority_PRIORITY_NEVER},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DefaultPriority(tt.battery, tt.disk, tt.podman); got != tt.want {
				t.Errorf("DefaultPriority(%v, %v, %v) = %v, want %v", tt.battery, tt.disk, tt.podman, got, tt.want)
			}
		})
	}
}

func TestPriorityValue(t *testing.T) {
	ranked := []struct {
		p    pb.Priority
		want int
	}{
		{pb.Priority_PRIORITY_PREFER, 1},
		{pb.Priority_PRIORITY_NORMAL, 2},
		{pb.Priority_PRIORITY_AVOID, 3},
	}
	for _, tt := range ranked {
		v, isRanked, err := PriorityValue(tt.p)
		if err != nil || !isRanked || v != tt.want {
			t.Errorf("PriorityValue(%v) = (%d, %v, %v), want (%d, true, nil)", tt.p, v, isRanked, err, tt.want)
		}
	}

	v, isRanked, err := PriorityValue(pb.Priority_PRIORITY_NEVER)
	if err != nil || isRanked || v != 0 {
		t.Errorf("PriorityValue(NEVER) = (%d, %v, %v), want (0, false, nil)", v, isRanked, err)
	}

	for _, bad := range []pb.Priority{pb.Priority_PRIORITY_UNSPECIFIED, pb.Priority(99)} {
		if _, _, err := PriorityValue(bad); err == nil {
			t.Errorf("PriorityValue(%v) returned no error", bad)
		}
	}
}

func TestCheckTier(t *testing.T) {
	id := uuid.UUID{7}
	for tier := 1; tier <= 4; tier++ {
		if err := CheckTier(tier, id); err != nil {
			t.Errorf("CheckTier(%d) = %v, want nil", tier, err)
		}
	}
	for _, tier := range []int{-1, 0, 5} {
		want := fmt.Sprintf("rank: invalid capability tier %d for node %s, want 1 to 4", tier, id)
		if err := CheckTier(tier, id); err == nil || err.Error() != want {
			t.Errorf("CheckTier(%d) = %v, want the error %q", tier, err, want)
		}
	}
}

func TestNew(t *testing.T) {
	id := uuid.UUID{7}
	tests := []struct {
		p    pb.Priority
		tier int
		want Rank
	}{
		{pb.Priority_PRIORITY_PREFER, 1, Rank{1, 1, id}},
		{pb.Priority_PRIORITY_NORMAL, 3, Rank{2, 3, id}},
		{pb.Priority_PRIORITY_AVOID, 4, Rank{3, 4, id}},
	}
	for _, tt := range tests {
		r, ranked, err := New(tt.p, tt.tier, id)
		if err != nil || !ranked || r != tt.want {
			t.Errorf("New(%v, %d) = (%+v, %v, %v), want (%+v, true, nil)", tt.p, tt.tier, r, ranked, err, tt.want)
		}
	}

	r, ranked, err := New(pb.Priority_PRIORITY_NEVER, 2, id)
	if err != nil || ranked || r != (Rank{}) {
		t.Errorf("New(NEVER) = (%+v, %v, %v), want (Rank{}, false, nil)", r, ranked, err)
	}
}

func TestNewRejectsInvalidInput(t *testing.T) {
	id := uuid.UUID{7}
	tests := []struct {
		name string
		p    pb.Priority
		tier int
		want string
	}{
		{"unspecified priority", pb.Priority_PRIORITY_UNSPECIFIED, 2, "rank: invalid priority PRIORITY_UNSPECIFIED for node " + id.String()},
		{"unknown priority", pb.Priority(99), 2, "rank: invalid priority 99 for node " + id.String()},
		{"tier zero", pb.Priority_PRIORITY_NORMAL, 0, "rank: invalid capability tier 0 for node " + id.String() + ", want 1 to 4"},
		{"tier five", pb.Priority_PRIORITY_NORMAL, 5, "rank: invalid capability tier 5 for node " + id.String() + ", want 1 to 4"},
		{"negative tier", pb.Priority_PRIORITY_PREFER, -1, "rank: invalid capability tier -1 for node " + id.String() + ", want 1 to 4"},
		{"never with a bad tier", pb.Priority_PRIORITY_NEVER, 9, "rank: invalid capability tier 9 for node " + id.String() + ", want 1 to 4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if r, ranked, err := New(tt.p, tt.tier, id); err == nil || err.Error() != tt.want {
				t.Fatalf("New(%v, %d) = (%+v, %v, %v), want the error %q", tt.p, tt.tier, r, ranked, err, tt.want)
			}
		})
	}
}
