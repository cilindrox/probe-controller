package probe

import (
	"context"
	"errors"
)

// ErrNotFound is returned when the remote probe no longer exists.
// The reconciler treats it as success, handling it as a 404/410 status.
var ErrNotFound = errors.New("probe not found")

// ErrPermanent marks failures that retries won't fix (bad credentials, 4xx).
// Excludes 408/429.
var ErrPermanent = errors.New("permanent error")

// Config is the provider-neutral startup configuration. Adapters read
// only the fields they need and validate them in their own New.
type Config struct {
	BaseURL string            // endpoint or base URL, meaning is provider-specific
	Token   string            // bearer credential, where applicable
	Options map[string]string // provider-specific settings
}

// Probe is the provider-neutral description of one uptime check.
// A route may map to several remote checks (one per hostname). The respective
// adapter decides how to fan out.
type Probe struct {
	Name      string
	Namespace string
	Source    string // <namespace>/<route-name>
	Hostnames []string
	Labels    map[string]string
}

type Provider interface {
	// Name is the value of --provider
	Name() string

	// Apply creates the probe when id == "", updates it otherwise.
	// Returns the provider's identifier, which the controller persists.
	Apply(ctx context.Context, p Probe, id string) (string, error)

	// Delete removes the probe. Returns ErrNotFound if missing.
	Delete(ctx context.Context, p Probe, id string) error

	// Fingerprint returns a unique string for the provider backend and config
	// context (endpoint, account, base URL).
	// This value is stored in the provider annotation and re-applied on
	// change. Provider definitions should keep this free of secret material.
	Fingerprint() string
}
