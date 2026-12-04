package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cilindrox/probe-controller/internal/probe"
)

const (
	triggerAnnotation    = "probe-controller.local/register"
	checksumAnnotation   = "probe-controller.local/checksum"
	externalIDAnnotation = "probe-controller.local/external-id"
	providerAnnotation   = "probe-controller.local/provider"
	finalizerName        = "probe-controller.local/finalizer"
)

type HTTPRouteWatcher struct {
	client.Client
	Provider probe.Provider
}

func (r *HTTPRouteWatcher) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var route gatewayv1.HTTPRoute
	if err := r.Get(ctx, req.NamespacedName, &route); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	base := route.DeepCopy()

	// Delete
	if !route.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&route, finalizerName) {
			if err := r.deleteProbe(ctx, &route); err != nil {
				return ctrl.Result{}, err
			}

			// Remove finalizer so k8s can complete deletion
			controllerutil.RemoveFinalizer(&route, finalizerName)
			if err := r.Patch(ctx, &route, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// If annotation was removed, clean up the finalizer
	if route.Annotations[triggerAnnotation] != "true" {
		if controllerutil.ContainsFinalizer(&route, finalizerName) {
			if err := r.deleteProbe(ctx, &route); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(&route, finalizerName)
			delete(route.Annotations, checksumAnnotation)
			delete(route.Annotations, externalIDAnnotation)
			delete(route.Annotations, providerAnnotation)
			return ctrl.Result{}, r.Patch(ctx, &route, client.MergeFrom(base))
		}
		return ctrl.Result{}, nil
	}

	// Ensure finalizer is registered before syncing
	if !controllerutil.ContainsFinalizer(&route, finalizerName) {
		controllerutil.AddFinalizer(&route, finalizerName)
		if err := r.Patch(ctx, &route, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Prevent dupe API calls on status-only updates
	currentHash, err := computeSpecHash(&route)
	if err != nil {
		return ctrl.Result{}, err
	}

	configChanged := route.Annotations[providerAnnotation] != r.Provider.Fingerprint()
	lastSyncedHash := route.Annotations[checksumAnnotation]
	if currentHash == lastSyncedHash && !configChanged {
		return ctrl.Result{}, nil
	}

	existingID := route.Annotations[externalIDAnnotation]
	if configChanged {
		if prev := route.Annotations[providerAnnotation]; prev != "" && existingID != "" {
			logger.Info("provider changed, existing probe left in place",
				"previousFingerprint", prev,
				"previousExternalID", existingID,
				"currentFingerprint", r.Provider.Fingerprint(),
			)
		}
		existingID = ""
	}

	id, err := r.Provider.Apply(ctx, probeFromRoute(&route), existingID)
	if err != nil {
		if errors.Is(err, probe.ErrPermanent) {
			logger.Error(err, "provider error, retrying later", "provider", r.Provider.Name())
			return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
		}
		return ctrl.Result{}, err
	}

	// Record checksum to avoid re-triggering on status updates
	if route.Annotations == nil {
		route.Annotations = make(map[string]string)
	}
	route.Annotations[checksumAnnotation] = currentHash
	route.Annotations[providerAnnotation] = r.Provider.Fingerprint()
	if id != "" {
		route.Annotations[externalIDAnnotation] = id
	} else {
		delete(route.Annotations, externalIDAnnotation)
	}
	if err := r.Patch(ctx, &route, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("synced probe", "provider", r.Provider.Name(), "externalID", id)
	return ctrl.Result{}, nil
}

func (r *HTTPRouteWatcher) deleteProbe(ctx context.Context, route *gatewayv1.HTTPRoute) error {
	logger := log.FromContext(ctx)

	stored := route.Annotations[providerAnnotation]
	id := route.Annotations[externalIDAnnotation]

	if stored != "" && stored != r.Provider.Fingerprint() {
		logger.Info("probe belongs to a previous provider config. skipping delete",
			"storedFingerprint", stored,
			"storedExternalID", id,
			"currentFingerprint", r.Provider.Fingerprint(),
			"route", client.ObjectKeyFromObject(route))
		return nil
	}

	err := r.Provider.Delete(ctx, probeFromRoute(route), id)
	switch {
	case err == nil, errors.Is(err, probe.ErrNotFound):
		return nil
	case errors.Is(err, probe.ErrPermanent):
		logger.Error(err, "provider error, dropping finalizer",
			"provider", r.Provider.Name(),
			"route", client.ObjectKeyFromObject(route))
		return nil
	default:
		return err
	}
}

// encode HTTPRoute spec and return a 16-char hex digest
func computeSpecHash(route *gatewayv1.HTTPRoute) (string, error) {
	data, err := json.Marshal(struct {
		Spec   gatewayv1.HTTPRouteSpec `json:"spec"`
		Labels map[string]string       `json:"labels,omitempty"`
	}{Spec: route.Spec, Labels: route.Labels})
	if err != nil {
		return "", fmt.Errorf("failed to marshal HTTPRoute spec: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8]), nil
}

func (r *HTTPRouteWatcher) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&gatewayv1.HTTPRoute{}).
		WithEventFilter(routeEventFilter()).
		Complete(r)
}

func routeEventFilter() predicate.Predicate {
	isTracked := func(obj client.Object) bool {
		if obj == nil {
			return false
		}
		return obj.GetAnnotations()[triggerAnnotation] == "true" ||
			controllerutil.ContainsFinalizer(obj, finalizerName)
	}

	return predicate.Funcs{

		CreateFunc: func(e event.CreateEvent) bool {
			return isTracked(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// ignore routes without the annotation/finalizer
			if !isTracked(e.ObjectOld) && !isTracked(e.ObjectNew) {
				return false
			}

			// reconcile if deletion started
			if e.ObjectNew.GetDeletionTimestamp() != nil && e.ObjectOld.GetDeletionTimestamp() == nil {
				return true
			}

			// reconcile if spec changed (generation incremented on spec updates)
			if e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration() {
				return true
			}

			// label edits don't update generation, but change the checksum
			if !equality.Semantic.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) {
				return true
			}

			oldTrigger := e.ObjectOld.GetAnnotations()[triggerAnnotation]
			newTrigger := e.ObjectNew.GetAnnotations()[triggerAnnotation]
			if oldTrigger != newTrigger {
				return true
			}

			oldHasFin := controllerutil.ContainsFinalizer(e.ObjectOld, finalizerName)
			newHasFin := controllerutil.ContainsFinalizer(e.ObjectNew, finalizerName)
			return oldHasFin != newHasFin
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// finalizer deletion is handled via UpdateEvent when
			// DeletionTimestamp is set.
			// This is a placeholder in case fallback cleanup is needed.
			return true
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return isTracked(e.Object)
		},
	}

}

func probeFromRoute(route *gatewayv1.HTTPRoute) probe.Probe {
	hosts := make([]string, 0, len(route.Spec.Hostnames))
	for _, h := range route.Spec.Hostnames {
		hosts = append(hosts, string(h))
	}
	return probe.Probe{
		Name:      route.Name,
		Namespace: route.Namespace,
		Source:    route.Namespace + "/" + route.Name,
		Hostnames: hosts,
		Labels:    route.Labels,
	}
}
