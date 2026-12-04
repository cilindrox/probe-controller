package provider

import (
	"fmt"

	"github.com/cilindrox/probe-controller/internal/probe"
	"github.com/cilindrox/probe-controller/internal/probe/webhook"
)

func Names() []string {
	return []string{"webhook"}
}

func New(name string, cfg probe.Config) (probe.Provider, error) {
	switch name {
	case "webhook":
		return webhook.New(cfg)
	default:
		return nil, fmt.Errorf("unknown probe provider %q (have %v)", name, Names())
	}
}
