package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/szatmary/homestead/internal/join"
)

// ErrNotLeaderEligible means a call that only a leader-eligible node may make
// was made on one that is not: a worker, whose priority is NEVER, or a node
// that its member view does not record as an approved member.
var ErrNotLeaderEligible = errors.New("daemon: this node is not leader-eligible: it is a worker, whose priority is NEVER, or not an approved member")

// IssueSetupCode issues a new setup code, replacing any earlier one, as the
// leader (spec §15, "Setup and login"): the authentication service's
// (Auth), which stores its hash. It is how join.Server answers
// IssueSetupCode, on the leader alone. A node that leads no longer when the
// code is written fails with ErrNotLeader or ErrNoLeader, and a worker with
// ErrNoStore.
func (c *Core) IssueSetupCode(ctx context.Context) (string, error) {
	svc, err := c.Auth()
	if err != nil {
		return "", err
	}
	return svc.IssueSetupCode(ctx)
}

// ResetPassword returns a new setup code, which replaces any earlier one, as
// `homestead reset-password` asks for it (spec §5): a leader issues it
// (IssueSetupCode), and a leader-eligible node that does not lead asks the
// leader for it (join.SetupCode), the leader first if it knows the leader's
// address, then every member whose address it knows. On a node that is not
// leader-eligible it is ErrNotLeaderEligible; when no leader gives the code,
// an error that satisfies errors.Is(err, ErrNoLeaderAnswered).
func (c *Core) ResetPassword(ctx context.Context) (string, error) {
	if !c.Ranked() {
		return "", ErrNotLeaderEligible
	}
	if c.IsLeader() {
		return c.IssueSetupCode(ctx)
	}
	code, err := join.SetupCode(ctx, c.leaderFirst(), c.peerClient)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoLeaderAnswered, err)
	}
	return code, nil
}
