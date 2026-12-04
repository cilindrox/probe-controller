package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cilindrox/probe-controller/internal/probe"
)

func TestNewRejectsInvalidBaseURL(t *testing.T) {
	for _, in := range []string{"", "://invalid-url", "hooks.example.com", "ftp://x"} {
		if _, err := New(probe.Config{BaseURL: in}); err == nil {
			t.Errorf("New(%q) = nil error, want rejection", in)
		}
	}
}

func TestPostClassifiesStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		notFound  bool
		permanent bool
	}{
		{name: "200 ok", code: http.StatusOK},
		{name: "201 created", code: http.StatusCreated},
		{name: "404 not found", code: http.StatusNotFound, notFound: true},
		{name: "410 gone", code: http.StatusGone, notFound: true},
		{name: "400 bad request", code: http.StatusBadRequest, permanent: true},
		{name: "401 unauthorized", code: http.StatusUnauthorized, permanent: true},
		{name: "403 forbidden", code: http.StatusForbidden, permanent: true},
		{name: "422 unprocessable entity", code: http.StatusUnprocessableEntity, permanent: true},
		{name: "408 request timeout", code: http.StatusRequestTimeout},
		{name: "429 too many requests", code: http.StatusTooManyRequests},
		{name: "500 internal server error", code: http.StatusInternalServerError},
		{name: "502 bad gateway", code: http.StatusBadGateway},
		{name: "503 service unavailable", code: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()

			p, err := New(probe.Config{BaseURL: srv.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			err = p.post(context.Background(), Payload{
				Event:     eventCreated,
				Name:      "app",
				Namespace: "default",
			})

			switch {
			case tc.code < 400:
				if err != nil {
					t.Fatalf("post(%d) = %v, want nil", tc.code, err)
				}
			case tc.notFound:
				if !errors.Is(err, probe.ErrNotFound) {
					t.Fatalf("post(%d) = %v, want ErrNotFound", tc.code, err)
				}
				if errors.Is(err, probe.ErrPermanent) {
					t.Fatalf("post(%d) = %v, must not also be ErrPermanent", tc.code, err)
				}
			case tc.permanent:
				if !errors.Is(err, probe.ErrPermanent) {
					t.Fatalf("post(%d) = %v, want ErrPermanent", tc.code, err)
				}
				if errors.Is(err, probe.ErrNotFound) {
					t.Fatalf("post(%d) = %v, must not also be ErrNotFound", tc.code, err)
				}
			default: // 4xx treated as transient, and every 5xx
				if err == nil {
					t.Fatalf("post(%d) = nil, want an error", tc.code)
				}
				if errors.Is(err, probe.ErrPermanent) || errors.Is(err, probe.ErrNotFound) {
					t.Fatalf("post(%d) = %v, want a plain transient error", tc.code, err)
				}
			}
		})
	}
}

func TestPostTransportErrorIsTransient(t *testing.T) {
	p, err := New(probe.Config{BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = p.post(context.Background(), Payload{Event: eventDeleted, Name: "app", Namespace: "default"})
	if err == nil {
		t.Fatal("post to a closed port returned nil")
	}
	if errors.Is(err, probe.ErrPermanent) || errors.Is(err, probe.ErrNotFound) {
		t.Fatalf("transport error classified as sentinel: %v", err)
	}
}

func TestPostSendsBearerToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p, err := New(probe.Config{BaseURL: srv.URL, Token: "s3cret"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.post(context.Background(), Payload{Event: eventCreated, Name: "app", Namespace: "default"}); err != nil {
		t.Fatalf("post: %v", err)
	}
	if want := "Bearer s3cret"; got != want {
		t.Fatalf("Authorization = %q, want %q", got, want)
	}
}

func TestApplyAndDeleteErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name   string
		call   func(*Provider) error
		wantIs error
		notIs  error
	}{
		{
			name: "Apply maps 404 to permanent",
			call: func(p *Provider) error {
				_, err := p.Apply(context.Background(), probe.Probe{Name: "app", Namespace: "default", Source: "default/app"}, "")
				return err
			},
			wantIs: probe.ErrPermanent,
			notIs:  probe.ErrNotFound,
		},
		{
			name: "Delete passes 404 through",
			call: func(p *Provider) error {
				return p.Delete(context.Background(), probe.Probe{Name: "app", Namespace: "default"}, "id-1")
			},
			wantIs: probe.ErrNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			p, err := New(probe.Config{BaseURL: srv.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			err = tc.call(p)
			if !errors.Is(err, tc.wantIs) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantIs)
			}
			if tc.notIs != nil && errors.Is(err, tc.notIs) {
				t.Fatalf("err = %v, must not also be %v", err, tc.notIs)
			}
		})
	}
}
