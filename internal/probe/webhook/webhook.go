package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/cilindrox/probe-controller/internal/probe"
)

const (
	eventCreated = "CREATED"
	eventUpdated = "UPDATED"
	eventDeleted = "DELETED"
)

type Payload struct {
	Event     string   `json:"event"`
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Hostnames []string `json:"hostnames,omitempty"`
}

type Provider struct {
	baseURL string
	token   string
	client  *http.Client
}

func New(cfg probe.Config) (*Provider, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("webhook provider: --api-url is required")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("webhook provider: invalid --api-url %q", cfg.BaseURL)
	}
	return &Provider{
		baseURL: cfg.BaseURL,
		token:   cfg.Token,
		client:  &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (p *Provider) Name() string { return "webhook" }

func (p *Provider) Apply(ctx context.Context, pr probe.Probe, id string) (string, error) {
	event := eventCreated
	if id != "" {
		event = eventUpdated
	}
	err := p.post(ctx, Payload{
		Event:     event,
		Name:      pr.Name,
		Namespace: pr.Namespace,
		Hostnames: pr.Hostnames,
	})
	if errors.Is(err, probe.ErrNotFound) {
		return "", fmt.Errorf("%w: webhook endpoint not found", probe.ErrPermanent)
	}
	if err != nil {
		return "", err
	}
	return pr.Source, nil
}

func (p *Provider) Delete(ctx context.Context, pr probe.Probe, id string) error {
	return p.post(ctx, Payload{
		Event:     eventDeleted,
		Name:      pr.Name,
		Namespace: pr.Namespace,
	})
}

func (p *Provider) Fingerprint() string {
	return p.Name() + "@" + p.baseURL
}

func (p *Provider) post(ctx context.Context, payload Payload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return probe.ErrNotFound
	}

	if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
		resp.StatusCode != http.StatusRequestTimeout &&
		resp.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("%w: http %d", probe.ErrPermanent, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	return nil
}
