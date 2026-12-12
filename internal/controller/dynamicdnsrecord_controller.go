/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	dnsv1alpha1 "github.com/imaustink/dynamic-dns-operator/api/v1alpha1"
	"github.com/imaustink/dynamic-dns-operator/internal/publicip"
)

// DNSEndpointGVK is external-dns's DNSEndpoint. The operator writes it as
// unstructured, so it needs no external-dns Go dependency.
var DNSEndpointGVK = schema.GroupVersionKind{Group: "externaldns.k8s.io", Version: "v1alpha1", Kind: "DNSEndpoint"}

const (
	// ConditionReady is True when the resolvers reached quorum and the
	// DNSEndpoint holds their answer.
	ConditionReady = "Ready"

	// ManagedByLabel marks the DNSEndpoints this operator writes.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// ManagedByValue is ManagedByLabel's value.
	ManagedByValue = "dynamic-dns-operator"

	defaultInterval = 5 * time.Minute
	// retryInterval is how soon to ask again after a failed check, when
	// that's sooner than the record's interval.
	retryInterval = time.Minute
	// lookupBudget bounds one round of queries.
	lookupBudget = 30 * time.Second
)

// DynamicDNSRecordReconciler reconciles a DynamicDNSRecord object
type DynamicDNSRecordReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Lookuper publicip.Lookuper
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=dns.imaustink.github.io,resources=dynamicdnsrecords,verbs=get;list;watch
// +kubebuilder:rbac:groups=dns.imaustink.github.io,resources=dynamicdnsrecords/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=dns.imaustink.github.io,resources=dynamicdnsrecords/finalizers,verbs=update
// +kubebuilder:rbac:groups=externaldns.k8s.io,resources=dnsendpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile asks the resolvers for the public address on the record's
// interval and keeps the DNSEndpoint named after the record pointed at it.
// Between checks, a reconcile (e.g. after someone edits or deletes the
// DNSEndpoint) repairs the DNSEndpoint from the address in status without
// asking again.
func (r *DynamicDNSRecordReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var rec dnsv1alpha1.DynamicDNSRecord
	if err := r.Get(ctx, req.NamespacedName, &rec); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rec.DeletionTimestamp.IsZero() {
		// The DNSEndpoint is owned by the record: garbage collection
		// removes it, and external-dns then removes the DNS record.
		return ctrl.Result{}, nil
	}

	now := r.now()
	interval := defaultInterval
	if rec.Spec.Interval != nil && rec.Spec.Interval.Duration > 0 {
		interval = rec.Spec.Interval.Duration
	}
	base := rec.DeepCopy()

	queries := queriesFor(&rec)
	quorum := publicip.Majority(len(queries))
	if rec.Spec.Quorum != nil {
		quorum = int(*rec.Spec.Quorum)
	}
	if quorum > len(queries) {
		r.setReady(&rec, metav1.ConditionFalse, "InvalidSpec",
			fmt.Sprintf("quorum %d is more than the %d resolvers", quorum, len(queries)))
		rec.Status.ObservedGeneration = rec.Generation
		readyGauge.WithLabelValues(rec.Namespace, rec.Name).Set(0)
		return ctrl.Result{}, r.patchStatus(ctx, base, &rec)
	}

	// Ask again only when a check is due or the spec changed; otherwise
	// repair from what the last check found.
	due := rec.Status.LastCheckTime == nil ||
		rec.Status.ObservedGeneration != rec.Generation ||
		now.Sub(rec.Status.LastCheckTime.Time) >= interval-time.Second
	requeue := interval
	if !due {
		requeue = interval - now.Sub(rec.Status.LastCheckTime.Time)
	}

	desired := rec.Status.Address
	if due {
		lctx, cancel := context.WithTimeout(ctx, lookupBudget)
		answers := publicip.Ask(lctx, r.Lookuper, queries)
		cancel()

		rec.Status.LastCheckTime = &metav1.Time{Time: now}
		rec.Status.ObservedGeneration = rec.Generation
		rec.Status.Resolvers = observations(answers)
		for _, a := range answers {
			result := "ok"
			if a.Err != nil {
				result = "error"
				log.V(1).Info("resolver failed", "resolver", a.Name, "error", a.Err.Error())
			}
			lookupsTotal.WithLabelValues(rec.Namespace, rec.Name, a.Name, result).Inc()
		}

		addr, votes, ok := publicip.Decide(answers, quorum)
		switch {
		case !ok:
			r.setReady(&rec, metav1.ConditionFalse, "NoQuorum",
				fmt.Sprintf("%d of %d resolvers agreed at best, %d needed; the record keeps %s",
					votes, len(queries), quorum, orNone(rec.Status.Address)))
			requeue = min(interval, retryInterval)
		case !rec.Spec.AllowPrivateAddresses && !publicip.IsPublic(addr):
			r.setReady(&rec, metav1.ConditionFalse, "NotPublic",
				fmt.Sprintf("the resolvers agree on %s, which isn't a public address; the record keeps %s (set allowPrivateAddresses to publish it)",
					addr, orNone(rec.Status.Address)))
		default:
			desired = addr.String()
			if desired != rec.Status.Address {
				if rec.Status.Address != "" {
					r.Recorder.Eventf(&rec, nil, "Normal", "AddressChanged", "Publish",
						"public address changed from %s to %s", rec.Status.Address, desired)
					log.Info("public address changed", "from", rec.Status.Address, "to", desired)
				}
				changesTotal.WithLabelValues(rec.Namespace, rec.Name).Inc()
				rec.Status.Address = desired
				rec.Status.LastChangeTime = &metav1.Time{Time: now}
			}
			r.setReady(&rec, metav1.ConditionTrue, "Published",
				fmt.Sprintf("%d of %d resolvers agree on %s", votes, len(queries), desired))
		}
	}

	// Keep (or repair) the DNSEndpoint at the last agreed address, even
	// when this check failed: a failed check never takes the record down.
	if desired != "" {
		rec.Status.Endpoint = rec.Name
		if err := r.ensureEndpoint(ctx, &rec, desired); err != nil {
			var conflict endpointConflict
			if !errors.As(err, &conflict) {
				return ctrl.Result{}, err
			}
			r.setReady(&rec, metav1.ConditionFalse, "EndpointConflict", conflict.Error())
		}
	}

	ready := 0.0
	if meta.IsStatusConditionTrue(rec.Status.Conditions, ConditionReady) {
		ready = 1
	}
	readyGauge.WithLabelValues(rec.Namespace, rec.Name).Set(ready)
	if err := r.patchStatus(ctx, base, &rec); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

type endpointConflict struct{ name string }

func (e endpointConflict) Error() string {
	return fmt.Sprintf("DNSEndpoint %s exists and isn't controlled by this record; rename the record or remove that DNSEndpoint", e.name)
}

// ensureEndpoint makes the DNSEndpoint named after rec hold one A record
// for rec.Spec.DNSName pointing at address.
func (r *DynamicDNSRecordReconciler) ensureEndpoint(ctx context.Context, rec *dnsv1alpha1.DynamicDNSRecord, address string) error {
	ep := &unstructured.Unstructured{}
	ep.SetGroupVersionKind(DNSEndpointGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: rec.Namespace, Name: rec.Name}, ep)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	want := desiredEndpoint(rec, address)
	if apierrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(rec, want, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, want)
	}
	if !metav1.IsControlledBy(ep, rec) {
		return endpointConflict{name: rec.Name}
	}

	if equality.Semantic.DeepEqual(ep.Object["spec"], want.Object["spec"]) &&
		equality.Semantic.DeepEqual(nonEmpty(ep.GetLabels()), nonEmpty(want.GetLabels())) &&
		equality.Semantic.DeepEqual(nonEmpty(ep.GetAnnotations()), nonEmpty(want.GetAnnotations())) {
		return nil
	}
	ep.Object["spec"] = want.Object["spec"]
	ep.SetLabels(want.GetLabels())
	ep.SetAnnotations(want.GetAnnotations())
	return r.Update(ctx, ep)
}

func desiredEndpoint(rec *dnsv1alpha1.DynamicDNSRecord, address string) *unstructured.Unstructured {
	ttl := rec.Spec.RecordTTL
	if ttl == 0 {
		ttl = 300
	}
	endpoint := map[string]any{
		"dnsName":    rec.Spec.DNSName,
		"recordType": "A",
		"recordTTL":  ttl,
		"targets":    []any{address},
	}
	if len(rec.Spec.Endpoint.ProviderSpecific) > 0 {
		ps := make([]any, 0, len(rec.Spec.Endpoint.ProviderSpecific))
		for _, p := range rec.Spec.Endpoint.ProviderSpecific {
			ps = append(ps, map[string]any{"name": p.Name, "value": p.Value})
		}
		endpoint["providerSpecific"] = ps
	}

	ep := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"endpoints": []any{endpoint}},
	}}
	ep.SetGroupVersionKind(DNSEndpointGVK)
	ep.SetNamespace(rec.Namespace)
	ep.SetName(rec.Name)
	labels := map[string]string{}
	maps.Copy(labels, rec.Spec.Endpoint.Labels)
	labels[ManagedByLabel] = ManagedByValue
	ep.SetLabels(labels)
	if len(rec.Spec.Endpoint.Annotations) > 0 {
		ep.SetAnnotations(rec.Spec.Endpoint.Annotations)
	}
	return ep
}

func nonEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

func queriesFor(rec *dnsv1alpha1.DynamicDNSRecord) []publicip.Query {
	if len(rec.Spec.Resolvers) == 0 {
		return publicip.Defaults()
	}
	qs := make([]publicip.Query, 0, len(rec.Spec.Resolvers))
	for _, res := range rec.Spec.Resolvers {
		qs = append(qs, publicip.Query{Name: res.Name, Server: res.Server, Query: res.Query, Type: res.Type, Class: res.Class})
	}
	return qs
}

func observations(answers []publicip.Answer) []dnsv1alpha1.ResolverObservation {
	obs := make([]dnsv1alpha1.ResolverObservation, 0, len(answers))
	for _, a := range answers {
		o := dnsv1alpha1.ResolverObservation{Name: a.Name}
		if a.Err != nil {
			o.Error = a.Err.Error()
		} else if a.Addr.IsValid() {
			o.Address = a.Addr.String()
		}
		obs = append(obs, o)
	}
	return obs
}

func orNone(address string) string {
	if address == "" {
		return "no address"
	}
	return address
}

func (r *DynamicDNSRecordReconciler) setReady(rec *dnsv1alpha1.DynamicDNSRecord, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&rec.Status.Conditions, metav1.Condition{
		Type:               ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: rec.Generation,
	})
}

func (r *DynamicDNSRecordReconciler) patchStatus(ctx context.Context, base, rec *dnsv1alpha1.DynamicDNSRecord) error {
	if equality.Semantic.DeepEqual(base.Status, rec.Status) {
		return nil
	}
	return r.Status().Patch(ctx, rec, client.MergeFrom(base))
}

func (r *DynamicDNSRecordReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager.
func (r *DynamicDNSRecordReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ep := &unstructured.Unstructured{}
	ep.SetGroupVersionKind(DNSEndpointGVK)
	return ctrl.NewControllerManagedBy(mgr).
		// Status writes don't bump the generation: without this predicate
		// every status patch would trigger another reconcile.
		For(&dnsv1alpha1.DynamicDNSRecord{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(ep).
		Named("dynamicdnsrecord").
		Complete(r)
}
