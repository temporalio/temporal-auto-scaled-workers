// Package handover is the contract between a WCI's handover source and its target, in either direction: the
// source creates the target pending, commits with a compare-and-swap on the target, or aborts.
package handover

import "context"

// Outcome is what a call to the target established. Unclear must never be read as Rejected: an activation that
// timed out may have committed, and aborting then would leave two live controllers.
type Outcome int

const (
	// Unclear: the call may or may not have taken effect. Retry an activation; a prepare can be aborted, since
	// the target is inert until activated.
	Unclear Outcome = iota
	// Accepted: the call took effect.
	Accepted
	// Rejected: the target definitely refused, e.g. it expired, was aborted or holds another token.
	Rejected
)

func (o Outcome) String() string {
	switch o {
	case Accepted:
		return "accepted"
	case Rejected:
		return "rejected"
	default:
		return "unclear"
	}
}

// Target is one direction's target, called by its source. Each implementation classifies its transport's
// errors into an Outcome, and returns the error behind a Rejected or Unclear outcome for logs and metrics.
type Target[Req any] interface {
	// Prepare creates the target pending: inert, invisible, and aborting itself unless activated in time.
	Prepare(ctx context.Context, req Req) (Outcome, error)
	// Activate commits if the target is still pending with the request's token, or already committed with it.
	// It also delivers the source's queued task-adds; a later call with a longer queue forwards the rest.
	Activate(ctx context.Context, req Req) (Outcome, error)
	// Abort closes a pending target. Best effort: a pending target also expires on its own.
	Abort(ctx context.Context, req Req) (Outcome, error)
}

// Of reads a call's result where the error is the only signal of doubt: an error is Unclear, otherwise ok
// says whether it was accepted.
func Of(ok bool, err error) Outcome {
	switch {
	case err != nil:
		return Unclear
	case ok:
		return Accepted
	default:
		return Rejected
	}
}
