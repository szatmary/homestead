package clustertest

import (
	"bytes"
	"log/slog"
	"os"
	"testing"
	"testing/synctest"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// canary is the value of a workload's environment variable, which no store's
// file may hold once every member holds the data key: each seals what it
// keeps, and compacts its file once it has sealed a value in place.
const canary = "kar-canary-7f3a"

// writeCanary writes, through n, which must lead, the workload canary, whose
// file holds the canary.
func writeCanary(t *testing.T, n *Node) {
	t.Helper()
	writeWorkload(t, n, "canary", append(examples.Hello(), "Environment=CANARY="+canary+"\n"...))
}

// sealedAtRest returns a condition that holds once every one of nodes holds
// the current data key, has no compaction of its store due, and holds the
// workload canary.
func sealedAtRest(t *testing.T, nodes ...*Node) func() bool {
	return func() bool {
		for _, n := range nodes {
			var holdsKey, due, held bool
			err := n.Core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
				var err error
				if _, holdsKey, err = kr.HeldCurrent(s); err != nil {
					return err
				}
				if due, err = s.CompactionDue(); err != nil {
					return err
				}
				_, held, err = records.WorkloadNamed(s, "canary")
				return err
			})
			if err != nil {
				t.Fatalf("%s: %v", n.Name, err)
			}
			if !holdsKey || due || !held {
				return false
			}
		}
		return true
	}
}

// noPlaintext fails the test if the store file of any of nodes holds the
// canary, or if any of them does not read the workload canary back.
func noPlaintext(t *testing.T, nodes ...*Node) {
	t.Helper()
	for _, n := range nodes {
		raw, err := os.ReadFile(nodefiles.StorePath(n.dir))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(canary)) {
			t.Errorf("%s's store.db holds the workload's plain value", n.Name)
		}
		w, _, err := records.WorkloadNamed(n.Core.Store(), "canary")
		if err != nil {
			t.Fatalf("%s: %v", n.Name, err)
		}
		if !bytes.Contains(w.Rec.GetFile(), []byte(canary)) {
			t.Errorf("%s reads the workload back as %q, want its file with %s", n.Name, w.Rec.GetFile(), canary)
		}
	}
}

// Every member keeps the store's values sealed at rest (spec §7.6, §7.7): a
// workload written once every member has joined is in no member's file, and
// every member reads it back.
func TestStoreHoldsNoPlaintext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		members := []*Node{leader, c.AddMember(pb.Priority_PRIORITY_NORMAL, 3), c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)}
		c.Advance(oneRound)
		writeCanary(t, leader)

		c.Eventually(sealedAtRest(t, members...), "a member does not hold the data key, has a compaction due, or holds no workload")
		noPlaintext(t, members...)
	})
}

// A member that joins once a workload was written takes the workload in, by
// replication, with its wrap of the data key, so before it holds the key: it
// keeps the workload plain, then seals it in place once it holds the key, and
// compacts its store between runs of its tasks (spec §7.7). Its file then
// holds no plain value, and it reads the workload back.
func TestJoinedMemberSealsInPlaceAndCompacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		writeCanary(t, leader)
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)

		c.Eventually(sealedAtRest(t, member), "the member does not hold the data key, has a compaction due, or holds no workload")
		if got := member.logged(slog.LevelInfo, "this node compacted its store"); len(got) != 1 {
			t.Fatalf("the member logged %q, want one compaction of its store", got)
		}
		noPlaintext(t, member)
	})
}
