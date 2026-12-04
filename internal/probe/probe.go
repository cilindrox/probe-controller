package probe

import (
	"context"
	"errors"
)

// ErrNotFound is returned by Delete when the remote probe no longer exists.
// The reconciler treats it as success, handling it as a 404/410 status.
var ErrNotFound = errors.New("probe not found")

// ErrPermanent marks failures that retries won't fix (bad credentials, 4xx).
var ErrPermanent = errors.New("permanent error")

// Provider-neutral description of one uptime check.
type Probe struct {
	Name      string // <namespace>/<route>/<host>
	Namespace string
	Source    string // <namespace>/<route-name>
	URL       string
	Hostname  string
	Labels    map[string]string // HTTPRoute labels/annotations, for filtering
}

type Provider interface {
	// Name is the value of --provider / PROBE_POVIDER
	Name() string

	// Apply creates the probe when id == "", updates it otherwise.
	// Returns the provider's identifier, which the controller persists.
	// A stale id must return ErrNotFound so the caller can recreate.
	Apply(ctx context.Context, p Probe, id string) (string, error)

	// Delete removes the probe. Returns ErrNotFound if missing.
	Delete(ctx context.Context, p Probe, id string) error
}
