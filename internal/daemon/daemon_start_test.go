package daemon

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// inNoCluster is the line a daemon logs as it starts in no cluster.
const inNoCluster = "INFO this node is in no cluster: it serves only its local socket, for homestead init or homestead join socket="

// A daemon that starts in no cluster says so, once, at Info, and what it
// serves, as a node that leaves its cluster says: its local socket alone,
// for homestead init or homestead join. A member that starts says that it
// is one, and nothing of the kind.
func TestStartSaysWhetherTheNodeIsInACluster(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	lines := &logtest.Lines{}
	cfg.Log = slog.New(lines)
	startDaemon(t, cfg).initialized(t)
	if got := lines.Take(); len(got) == 0 || got[0] != inNoCluster+nodefiles.SocketPath(cfg.DataDir) || strings.Count(strings.Join(got, "\n"), "in no cluster") != 1 {
		t.Errorf("a daemon that started in no cluster logged %q, want first, once, %q", got, inNoCluster+nodefiles.SocketPath(cfg.DataDir))
	}

	cfg = stopped(t)
	cfg.Log = slog.New(lines)
	startDaemon(t, cfg)
	logged := strings.Join(lines.Take(), "\n")
	if strings.Contains(logged, "in no cluster") || !strings.Contains(logged, "INFO this node is a member of its cluster") {
		t.Errorf("a member that started logged %q, want that it is a member, and nothing of being in no cluster", logged)
	}
}
