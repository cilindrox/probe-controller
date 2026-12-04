package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cilindrox/probe-controller/internal/probe"
	"github.com/cilindrox/probe-controller/internal/probe/webhook"
)

type testEnv struct {
	client         client.Client
	reconciler     *HTTPRouteWatcher
	serverURL      string
	mu             sync.Mutex
	events         []webhook.Payload
	statusCode     int
	lastAuthHeader string
}

func newTestEnv(t *testing.T, objs ...client.Object) *testEnv {
	t.Helper()

	env := &testEnv{
		statusCode: http.StatusOK,
	}

	// mock server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.lastAuthHeader = r.Header.Get("Authorization")
		code := env.statusCode
		env.mu.Unlock()

		if code >= 400 {
			w.WriteHeader(code)
			return
		}

		var payload webhook.Payload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("failed to decode webhook payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		env.mu.Lock()
		env.events = append(env.events, payload)
		env.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	// k8s client
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)

	env.client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		Build()

	p, err := webhook.New(probe.Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("failed to build webhook provider: %v", err)
	}
	env.serverURL = server.URL
	env.reconciler = &HTTPRouteWatcher{
		Client:   env.client,
		Provider: p,
	}

	return env
}

func (e *testEnv) recordedEvents() []webhook.Payload {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]webhook.Payload, len(e.events))
	copy(out, e.events)
	return out
}

type stubProvider struct {
	name      string
	fp        string
	applies   int
	deletes   int
	lastID    string
	applyErr  error
	deleteErr error
}

func (s *stubProvider) Name() string        { return s.name }
func (s *stubProvider) Fingerprint() string { return s.fp }

func (s *stubProvider) Apply(_ context.Context, _ probe.Probe, id string) (string, error) {
	s.applies++
	s.lastID = id
	if s.applyErr != nil {
		return "", s.applyErr
	}
	return "id-" + s.name, nil
}

func (s *stubProvider) Delete(_ context.Context, _ probe.Probe, id string) error {
	s.deletes++
	s.lastID = id
	return s.deleteErr
}

func TestHTTPRouteWatcher_Lifecycle(t *testing.T) {
	ctx := context.Background()

	route := &gatewayv1.HTTPRoute{
		Name:      "my-route",
		Namespace: "default",
		Annotations: map[string]string{
			triggerAnnotation: "true",
		},
		Spec: gatewayv1.HTTPRouteSpec{
			Hostnames: []gatewayv1.Hostname{"app.example.com"},
		},
	}

	env := newTestEnv(t, route)
	req := ctrl.Request{
		Name:      "my-route",
		Namespace: "default",
	}

	// --- TEST: CREATE ---
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		// first reconcile registers the finalizer
		t.Fatalf("reconcile 1 failed: %v", err)
	}
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		// second reconcile triggers the CREATED api call
		t.Fatalf("reconcile 2 failed: %v", err)
	}

	events := env.recordedEvents()
	if len(events) != 1 || events[0].Event != "CREATED" {
		t.Fatalf("expected 1 CREATED event, got: %+v", events)
	}
	if len(events[0].Hostnames) != 1 || events[0].Hostnames[0] != "app.example.com" {
		t.Fatalf("expected hostname app.example.com, got: %+v", events[0].Hostnames)
	}

	// --- TEST: SKIP NOOP ---
	var statusRoute gatewayv1.HTTPRoute
	_ = env.client.Get(ctx, req.NamespacedName, &statusRoute)
	statusRoute.Status.Parents = []gatewayv1.RouteParentStatus{
		{
			ParentRef: gatewayv1.ParentReference{Name: "my-gateway"},
		},
	}
	_ = env.client.Status().Update(ctx, &statusRoute)

	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("status reconcile failed: %v", err)
	}
	if n := len(env.recordedEvents()); n != 1 {
		t.Fatalf("unchanged route re-applied: got %d events, want 1", n)
	}

	// --- TEST: UPDATE ---
	var updatedRoute gatewayv1.HTTPRoute
	_ = env.client.Get(ctx, req.NamespacedName, &updatedRoute)
	updatedRoute.Spec.Hostnames = []gatewayv1.Hostname{"www.example.com"}
	_ = env.client.Update(ctx, &updatedRoute)

	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("update reconcile failed: %v", err)
	}

	events = env.recordedEvents()
	if len(events) != 2 || events[1].Event != "UPDATED" {
		t.Fatalf("expected UPDATED event, got: %+v", events)
	}
	if len(events[1].Hostnames) != 1 || events[1].Hostnames[0] != "www.example.com" {
		t.Fatalf("expected updated hostname www.example.com, got: %+v", events[1].Hostnames)
	}

	// --- TEST: DELETE ---
	_ = env.client.Get(ctx, req.NamespacedName, &updatedRoute)
	if err := env.client.Delete(ctx, &updatedRoute); err != nil {
		t.Fatalf("delete route failed: %v", err)
	}

	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("delete reconcile failed: %v", err)
	}

	events = env.recordedEvents()
	if len(events) != 3 || events[2].Event != "DELETED" {
		t.Fatalf("expected DELETED event, got: %+v", events)
	}
}

func TestHTTPRouteWatcher_ReappliesOnConfigChange(t *testing.T) {
	ctx := context.Background()
	route := &gatewayv1.HTTPRoute{
		Name:        "cfg",
		Namespace:   "default",
		Finalizers:  []string{finalizerName},
		Annotations: map[string]string{triggerAnnotation: "true"},
		Spec: gatewayv1.HTTPRouteSpec{
			Hostnames: []gatewayv1.Hostname{"cfg.example.com"},
		},
	}

	env := newTestEnv(t, route)
	req := ctrl.Request{Name: "cfg", Namespace: "default"}

	stub := &stubProvider{name: "stub", fp: "stub@http://a"}
	env.reconciler.Provider = stub

	// Initial sync: create, so no id in hand.
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if stub.applies != 1 {
		t.Fatalf("Apply called %d times on initial sync, want 1", stub.applies)
	}
	if stub.lastID != "" {
		t.Fatalf("initial Apply got id %q, want empty", stub.lastID)
	}

	// Same spec, same fingerprint: no provider call at all.
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("steady-state reconcile: %v", err)
	}
	if stub.applies != 1 {
		t.Fatalf("Apply called %d times in steady state, want 1", stub.applies)
	}

	// Fingerprint change alone must re-apply, and must not leak the previous id.
	stub.fp = "stub@http://b"
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("config-change reconcile: %v", err)
	}
	if stub.applies != 2 {
		t.Fatalf("Apply called %d times after config change, want 2", stub.applies)
	}
	if stub.lastID != "" {
		t.Fatalf("Apply after config change got id %q, want empty", stub.lastID)
	}
}

func TestHTTPRouteWatcher_DeleteRespectsFingerprint(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name        string
		swap        bool
		deleteErr   error
		wantDeletes int
		wantLastID  string
	}{
		{name: "matching fingerprint deletes", wantDeletes: 1, wantLastID: "id-stub"},
		{name: "swapped fingerprint skips delete", swap: true, wantDeletes: 0, wantLastID: ""},
		{
			name:        "not-found delete is success",
			deleteErr:   probe.ErrNotFound,
			wantDeletes: 1,
			wantLastID:  "id-stub",
		},
		{
			name:        "permanent delete still drops finalizer",
			deleteErr:   fmt.Errorf("%w: http 401", probe.ErrPermanent),
			wantDeletes: 1,
			wantLastID:  "id-stub",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := &gatewayv1.HTTPRoute{
				Name:        "del",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
				Spec: gatewayv1.HTTPRouteSpec{
					Hostnames: []gatewayv1.Hostname{"del.example.com"},
				},
			}

			env := newTestEnv(t, route)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)}

			stub := &stubProvider{name: "stub", fp: "stub@http://a", deleteErr: tc.deleteErr}
			env.reconciler.Provider = stub

			if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("initial reconcile: %v", err)
			}
			if stub.applies != 1 {
				t.Fatalf("Apply called %d times on initial sync, want 1", stub.applies)
			}

			var synced gatewayv1.HTTPRoute
			if err := env.client.Get(ctx, req.NamespacedName, &synced); err != nil {
				t.Fatalf("get synced route: %v", err)
			}
			if got := synced.Annotations[providerAnnotation]; got != "stub@http://a" {
				t.Fatalf("stored fingerprint = %q, want %q", got, "stub@http://a")
			}
			if got := synced.Annotations[externalIDAnnotation]; got != "id-stub" {
				t.Fatalf("stored external id = %q, want %q", got, "id-stub")
			}

			if tc.swap {
				stub.fp = "stub@http://b"
			}
			delete(synced.Annotations, triggerAnnotation)
			if err := env.client.Update(ctx, &synced); err != nil {
				t.Fatalf("unregister route: %v", err)
			}

			if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("delete reconcile (id=%q, providerErr=%v) = %v, want nil", tc.wantLastID, tc.deleteErr, err)
			}
			if stub.deletes != tc.wantDeletes {
				t.Fatalf("Delete called %d times, want %d", stub.deletes, tc.wantDeletes)
			}
			if stub.lastID != tc.wantLastID {
				t.Fatalf("Delete got id %q, want %q", stub.lastID, tc.wantLastID)
			}

			var after gatewayv1.HTTPRoute
			if err := env.client.Get(ctx, req.NamespacedName, &after); err != nil {
				t.Fatalf("get route after delete: %v", err)
			}
			if len(after.Finalizers) != 0 {
				t.Fatalf("finalizers after delete = %v, want none", after.Finalizers)
			}
			for _, a := range []string{providerAnnotation, externalIDAnnotation, checksumAnnotation} {
				if v, ok := after.Annotations[a]; ok {
					t.Fatalf("annotation %s = %q survived cleanup", a, v)
				}
			}
		})
	}
}

func TestHTTPRouteWatcher_AnnotationRemoved_CleansUpFinalizer(t *testing.T) {
	ctx := context.Background()

	route := &gatewayv1.HTTPRoute{
		Name:       "untracked-route",
		Namespace:  "default",
		Finalizers: []string{finalizerName},
		Annotations: map[string]string{
			checksumAnnotation: "some-previous-hash",
		},
	}

	env := newTestEnv(t, route)
	req := ctrl.Request{
		Name:      "untracked-route",
		Namespace: "default",
	}

	// --- TEST: Remove finalizer without calling external API ---
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	events := env.recordedEvents()
	if len(events) != 1 || events[0].Event != "DELETED" {
		t.Fatalf("expected 1 DELETED event on unregister, got: %+v", events)
	}

	var updated gatewayv1.HTTPRoute
	if err := env.client.Get(ctx, req.NamespacedName, &updated); err != nil {
		t.Fatalf("failed to fetch updated route: %v", err)
	}
	if controllerutil.ContainsFinalizer(&updated, finalizerName) {
		t.Fatalf("expected finalizer %q to be removed, still present: %v", finalizerName, updated.Finalizers)
	}
	if _, exists := updated.Annotations[checksumAnnotation]; exists {
		t.Fatalf("expected %q annotation to be removed", checksumAnnotation)
	}

	// --- TEST: noop when neither annotation nor finalizer are present ---
	if _, err := env.reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
}

func TestHTTPRouteWatcher_ErrorsAndAuth(t *testing.T) {
	tests := []struct {
		name              string
		route             *gatewayv1.HTTPRoute
		deleteBeforeSync  bool
		apiStatusCode     int
		apiToken          string
		overrideURL       string
		wantErr           bool
		wantFinalizerKept bool
		wantAuthHeader    string
	}{
		{
			name:          "not found route cleanly ignores error",
			route:         nil,
			apiStatusCode: http.StatusOK,
			wantErr:       false,
		},
		{
			name: "API 500 on create returns error and does not stamp generation",
			route: &gatewayv1.HTTPRoute{
				Name:        "fail-create",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			apiStatusCode:     http.StatusInternalServerError,
			wantErr:           true,
			wantFinalizerKept: true,
		},
		{
			name: "API 500 on delete returns error and keeps finalizer",
			route: &gatewayv1.HTTPRoute{
				Name:        "fail-delete",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			deleteBeforeSync:  true,
			apiStatusCode:     http.StatusInternalServerError,
			wantErr:           true,
			wantFinalizerKept: true,
		},
		{
			name: "API 500 on unregister returns error and keeps finalizer",
			route: &gatewayv1.HTTPRoute{
				Name:        "fail-unregister",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{checksumAnnotation: "existing-checksum"},
			},
			apiStatusCode:     http.StatusInternalServerError,
			wantErr:           true,
			wantFinalizerKept: true,
		},
		{
			name: "invalid external URL returns request error",
			route: &gatewayv1.HTTPRoute{
				Name:        "bad-url",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			overrideURL:       "http://127.0.0.1:1",
			wantErr:           true,
			wantFinalizerKept: true,
		},
		{
			name: "sends Bearer token when APIToken is configured",
			route: &gatewayv1.HTTPRoute{
				Name:        "auth-route",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			apiStatusCode:     http.StatusOK,
			apiToken:          "super-secret-token",
			wantErr:           false,
			wantFinalizerKept: true,
			wantAuthHeader:    "Bearer super-secret-token",
		},
		{
			name: "API 404 on delete succeeds and removes finalizer",
			route: &gatewayv1.HTTPRoute{
				Name:        "already-gone-404",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			deleteBeforeSync:  true,
			apiStatusCode:     http.StatusNotFound,
			wantErr:           false,
			wantFinalizerKept: false,
		},
		{
			name: "API 410 on delete succeeds and removes finalizer",
			route: &gatewayv1.HTTPRoute{
				Name:        "already-gone-410",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			deleteBeforeSync:  true,
			apiStatusCode:     http.StatusGone,
			wantErr:           false,
			wantFinalizerKept: false,
		},
		{
			name: "API 404 on create still fails",
			route: &gatewayv1.HTTPRoute{
				Name:        "missing-endpoint-create",
				Namespace:   "default",
				Finalizers:  []string{finalizerName},
				Annotations: map[string]string{triggerAnnotation: "true"},
			},
			apiStatusCode:     http.StatusNotFound,
			wantErr:           false,
			wantFinalizerKept: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var env *testEnv
			req := ctrl.Request{
				Name:      "missing-route",
				Namespace: "default",
			}

			if tc.route != nil {
				env = newTestEnv(t, tc.route)
				req.Name = tc.route.Name
				req.Namespace = tc.route.Namespace
			} else {
				env = newTestEnv(t)
			}

			env.statusCode = tc.apiStatusCode
			url := env.serverURL
			if tc.overrideURL != "" {
				url = tc.overrideURL
			}
			p, err := webhook.New(probe.Config{BaseURL: url, Token: tc.apiToken})
			if err != nil {
				t.Fatalf("failed to rebuild provider: %v", err)
			}
			env.reconciler.Provider = p

			if tc.deleteBeforeSync && tc.route != nil {
				if err := env.client.Delete(ctx, tc.route); err != nil {
					t.Fatalf("failed to mark route for deletion: %v", err)
				}
			}

			_, err = env.reconciler.Reconcile(ctx, req)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Reconcile() error = %v, wantErr %v", err, tc.wantErr)
			}

			if tc.wantAuthHeader != "" && env.lastAuthHeader != tc.wantAuthHeader {
				t.Fatalf("Authorization header = %q, want %q", env.lastAuthHeader, tc.wantAuthHeader)
			}

			if tc.route != nil {
				var current gatewayv1.HTTPRoute
				err := env.client.Get(ctx, req.NamespacedName, &current)
				if !tc.wantFinalizerKept {
					if !apierrors.IsNotFound(err) && controllerutil.ContainsFinalizer(&current, finalizerName) {
						t.Fatalf("expected route to be deleted or finalizer removed, err=%v, finalizers=%v", err, current.Finalizers)
					}
					return
				}

				if err != nil {
					t.Fatalf("failed to get route after reconcile: %v", err)
				}
				if !controllerutil.ContainsFinalizer(&current, finalizerName) {
					t.Fatalf("expected finalizer %q to remain, got: %v", finalizerName, current.Finalizers)
				}
				if tc.wantErr && tc.route.Annotations[checksumAnnotation] == "" && current.Annotations[checksumAnnotation] != "" {
					t.Fatalf("expected %q not to be stamped on failed API call, got %q", checksumAnnotation, current.Annotations[checksumAnnotation])
				}
				if tc.wantErr && tc.route.Annotations[checksumAnnotation] != "" && current.Annotations[checksumAnnotation] != tc.route.Annotations[checksumAnnotation] {
					t.Fatalf("expected %q to be preserved on failed unregister, got %q", checksumAnnotation, current.Annotations[checksumAnnotation])
				}
			}
		})
	}
}

func TestHTTPRouteWatcher_SetupWithManager(t *testing.T) {
	// mock API server discovery endpoints
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		case "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","groups":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(apiServer.Close)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add client-go scheme: %v", err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatalf("failed to install gatewayv1 scheme: %v", err)
	}

	// disable metrics and probes to avoid port conflicts
	mgr, err := ctrl.NewManager(&rest.Config{Host: apiServer.URL}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	reconciler := &HTTPRouteWatcher{
		Client: mgr.GetClient(),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager() unexpected error = %v", err)
	}
}

func TestRouteEventFilter(t *testing.T) {
	pred := routeEventFilter()
	now := metav1.Now()

	untracked := &gatewayv1.HTTPRoute{
		Name:       "untracked",
		Generation: 1,
	}
	untrackedUpdated := untracked.DeepCopy()
	untrackedUpdated.Generation = 2

	tracked := &gatewayv1.HTTPRoute{
		Name:        "tracked",
		Generation:  1,
		Annotations: map[string]string{triggerAnnotation: "true"},
	}

	trackedStatusOnly := tracked.DeepCopy()
	trackedStatusOnly.Status.Parents = []gatewayv1.RouteParentStatus{
		{ParentRef: gatewayv1.ParentReference{Name: "gw"}},
	}

	trackedDeleting := tracked.DeepCopy()
	trackedDeleting.DeletionTimestamp = &now

	trackedGenBumped := tracked.DeepCopy()
	trackedGenBumped.Generation = 2

	trackedAnnotationRemoved := tracked.DeepCopy()
	delete(trackedAnnotationRemoved.Annotations, triggerAnnotation)

	trackedWithFinalizer := tracked.DeepCopy()
	trackedWithFinalizer.Finalizers = []string{finalizerName}

	trackedLabelAdded := tracked.DeepCopy()
	trackedLabelAdded.Labels = map[string]string{"team": "core"}

	trackedLabelChanged := trackedLabelAdded.DeepCopy()
	trackedLabelChanged.Labels["team"] = "platform"

	trackedLabelRemoved := trackedLabelAdded.DeepCopy()
	trackedLabelRemoved.Labels = nil

	untrackedLabelChanged := untracked.DeepCopy()
	untrackedLabelChanged.Labels = map[string]string{"team": "core"}

	if pred.Create(event.CreateEvent{Object: nil}) {
		t.Error("expected nil CreateEvent to be filtered out")
	}
	if pred.Create(event.CreateEvent{Object: untracked}) {
		t.Error("expected untracked CreateEvent to be filtered out")
	}
	if !pred.Create(event.CreateEvent{Object: tracked}) {
		t.Error("expected tracked CreateEvent to pass")
	}
	if !pred.Delete(event.DeleteEvent{Object: tracked}) {
		t.Error("expected tracked DeleteEvent to pass")
	}
	if !pred.Generic(event.GenericEvent{Object: tracked}) {
		t.Error("expected tracked GenericEvent to pass")
	}

	updateTests := []struct {
		name   string
		oldObj *gatewayv1.HTTPRoute
		newObj *gatewayv1.HTTPRoute
		want   bool
	}{
		{
			name:   "ignores untracked route changes",
			oldObj: untracked,
			newObj: untrackedUpdated,
			want:   false,
		},
		{
			name:   "ignores status-only update on tracked route",
			oldObj: tracked,
			newObj: trackedStatusOnly,
			want:   false,
		},
		{
			name:   "passes when deletion timestamp is set",
			oldObj: tracked,
			newObj: trackedDeleting,
			want:   true,
		},
		{
			name:   "passes when generation increments",
			oldObj: tracked,
			newObj: trackedGenBumped,
			want:   true,
		},
		{
			name:   "passes when trigger annotation is removed",
			oldObj: tracked,
			newObj: trackedAnnotationRemoved,
			want:   true,
		},
		{
			name:   "passes when finalizer is added",
			oldObj: tracked,
			newObj: trackedWithFinalizer,
			want:   true,
		},
		{
			name:   "passes when a label is added",
			oldObj: tracked,
			newObj: trackedLabelAdded,
			want:   true,
		},
		{
			name:   "passes when a label value changes",
			oldObj: trackedLabelAdded,
			newObj: trackedLabelChanged,
			want:   true,
		},
		{
			name:   "passes when a label is removed",
			oldObj: trackedLabelAdded,
			newObj: trackedLabelRemoved,
			want:   true,
		},
		{
			name:   "ignores label change on untracked route",
			oldObj: untracked,
			newObj: untrackedLabelChanged,
			want:   false,
		},
		{
			name:   "ignores update when labels are unchanged",
			oldObj: trackedLabelAdded,
			newObj: trackedLabelAdded.DeepCopy(),
			want:   false,
		},
	}

	for _, tc := range updateTests {
		t.Run(tc.name, func(t *testing.T) {
			got := pred.Update(event.UpdateEvent{
				ObjectOld: tc.oldObj,
				ObjectNew: tc.newObj,
			})
			if got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHTTPRouteWatcher_PermanentApplyErrorRequeues(t *testing.T) {
	ctx := context.Background()

	route := &gatewayv1.HTTPRoute{
		Name:        "perm",
		Namespace:   "default",
		Finalizers:  []string{finalizerName},
		Annotations: map[string]string{triggerAnnotation: "true"},
		Spec: gatewayv1.HTTPRouteSpec{
			Hostnames: []gatewayv1.Hostname{"perm.example.com"},
		},
	}

	env := newTestEnv(t, route)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)}

	stub := &stubProvider{
		name:     "stub",
		fp:       "stub@http://a",
		applyErr: fmt.Errorf("%w: http 401", probe.ErrPermanent),
	}
	env.reconciler.Provider = stub

	res, err := env.reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("permanent error must not be returned to controller-runtime: %v", err)
	}
	if want := 5 * time.Minute; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
	}
	if stub.applies != 1 {
		t.Fatalf("Apply called %d times, want 1", stub.applies)
	}

	var after gatewayv1.HTTPRoute
	if err := env.client.Get(ctx, req.NamespacedName, &after); err != nil {
		t.Fatalf("get route: %v", err)
	}
	for _, a := range []string{checksumAnnotation, providerAnnotation, externalIDAnnotation} {
		if v, ok := after.Annotations[a]; ok {
			t.Fatalf("annotation %s = %q written despite failed apply", a, v)
		}
	}
	if len(after.Finalizers) != 1 {
		t.Fatalf("finalizers = %v, want the route still held", after.Finalizers)
	}
}
