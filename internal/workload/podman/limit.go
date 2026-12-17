package podman

import (
	"context"
	"fmt"
	"time"
)

// versionTimeout bounds a run of podman --version, for the Doctor's Podman
// check.
const versionTimeout = 10 * time.Second

// limitError is the end of a command run within withLimit's bound once its
// limit, a whole number of seconds, passed and killed it: a few words with
// the limit, for a check's Found and a refusal's error.
type limitError struct{ limit time.Duration }

func (e *limitError) Error() string {
	return fmt.Sprintf("took longer than %d seconds", e.limit/time.Second)
}

// withLimit returns ctx bounded by limit, whose cause, once the bound ends
// it, is a *limitError.
func withLimit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, limit, &limitError{limit})
}

// endOf returns why a command run within ctx failed with err: ctx's cause
// if ctx has ended, which killed the command, as a *limitError when its own
// bound ended it; err otherwise.
func endOf(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
