package provider

import (
	"strings"
	"testing"

	"github.com/cilindrox/probe-controller/internal/probe"
)

func TestNewKnownProviders(t *testing.T) {
	fixtures := map[string]probe.Config{
		"webhook": {BaseURL: "http://example.invalid"},
	}

	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			cfg, ok := fixtures[name]
			if !ok {
				t.Fatalf("no test config for %q: update fixtures", name)
			}

			p, err := New(name, cfg)
			if err != nil {
				t.Fatalf("New(%q): %v", name, err)
			}
			if got := p.Name(); got != name {
				t.Errorf("Name() = %q, want %q", got, name)
			}
		})
	}
}

func TestNewUnknownProvider(t *testing.T) {
	_, err := New("nope", probe.Config{})
	if err == nil {
		t.Fatal("expected error for unknown provider")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("error should name the bad value, got: %v", err)
	}
	if !strings.Contains(err.Error(), "webhook") {
		t.Errorf("error should list valid names, got: %v", err)
	}
}
