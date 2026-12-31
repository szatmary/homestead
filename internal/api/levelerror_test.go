package api

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/records"
)

// A call that needs a release that not every member is on is
// FailedPrecondition, naming the machines to update in a few words.
func TestLevelErrorIsFailedPrecondition(t *testing.T) {
	refused := fmt.Errorf("join: approve node: %w", &records.LevelError{Need: 1, Behind: []string{"node-a", "node-b"}})
	call := errorCodes(Errors{}, slog.New(slog.DiscardHandler))(func(context.Context, connect.Spec, connect.ServerStream) error { return refused })
	err := call(t.Context(), connect.Spec{}, nil)
	if want := connect.NewError(connect.CodeFailedPrecondition, "update node-a, node-b first"); connect.CodeOf(err) != want.Code() || err.Error() != want.Error() {
		t.Errorf("the call ended with %v, want %v", err, want)
	}
}
