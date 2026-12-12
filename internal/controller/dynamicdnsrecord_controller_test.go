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
	"net/netip"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dnsv1alpha1 "github.com/imaustink/dynamic-dns-operator/api/v1alpha1"
	"github.com/imaustink/dynamic-dns-operator/internal/publicip"
)

// fakeLookuper answers each resolver by name from a map, and counts calls.
type fakeLookuper struct {
	mu      sync.Mutex
	answers map[string]string
	calls   int
}

func (f *fakeLookuper) set(answers map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = answers
}

func (f *fakeLookuper) Lookup(_ context.Context, q publicip.Query) (netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	s, ok := f.answers[q.Name]
	if !ok {
		return netip.Addr{}, errors.New("timeout")
	}
	return netip.MustParseAddr(s), nil
}

func (f *fakeLookuper) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func all(addr string) map[string]string {
	return map[string]string{"google": addr, "opendns": addr, "cloudflare": addr}
}

var _ = Describe("DynamicDNSRecord Controller", func() {
	const ns = "default"
	var (
		ctx      context.Context
		name     string
		key      types.NamespacedName
		lookuper *fakeLookuper
		recorder *events.FakeRecorder
		r        *DynamicDNSRecordReconciler
		clock    time.Time
		counter  int
	)

	reconcileOnce := func() reconcile.Result {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	getRecord := func() *dnsv1alpha1.DynamicDNSRecord {
		rec := &dnsv1alpha1.DynamicDNSRecord{}
		Expect(k8sClient.Get(ctx, key, rec)).To(Succeed())
		return rec
	}
	getEndpoint := func() (*unstructured.Unstructured, error) {
		ep := &unstructured.Unstructured{}
		ep.SetGroupVersionKind(DNSEndpointGVK)
		return ep, k8sClient.Get(ctx, key, ep)
	}
	targets := func(ep *unstructured.Unstructured) []string {
		eps, _, _ := unstructured.NestedSlice(ep.Object, "spec", "endpoints")
		Expect(eps).To(HaveLen(1))
		ts, _, _ := unstructured.NestedStringSlice(eps[0].(map[string]any), "targets")
		return ts
	}
	ready := func(rec *dnsv1alpha1.DynamicDNSRecord) *metav1.Condition {
		return meta.FindStatusCondition(rec.Status.Conditions, ConditionReady)
	}
	create := func(mutate func(*dnsv1alpha1.DynamicDNSRecord)) {
		rec := &dnsv1alpha1.DynamicDNSRecord{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       dnsv1alpha1.DynamicDNSRecordSpec{DNSName: "lab.example.com"},
		}
		if mutate != nil {
			mutate(rec)
		}
		Expect(k8sClient.Create(ctx, rec)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		counter++
		name = "lab-" + string(rune('a'+counter))
		key = types.NamespacedName{Name: name, Namespace: ns}
		lookuper = &fakeLookuper{answers: all("166.113.38.187")}
		recorder = events.NewFakeRecorder(10)
		clock = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		r = &DynamicDNSRecordReconciler{
			Client:   k8sClient,
			Scheme:   scheme.Scheme,
			Recorder: recorder,
			Lookuper: lookuper,
			Now:      func() time.Time { return clock },
		}
	})

	AfterEach(func() {
		rec := &dnsv1alpha1.DynamicDNSRecord{}
		if err := k8sClient.Get(ctx, key, rec); err == nil {
			Expect(k8sClient.Delete(ctx, rec)).To(Succeed())
		}
		// envtest runs no garbage collector: remove the endpoint too.
		if ep, err := getEndpoint(); err == nil {
			Expect(k8sClient.Delete(ctx, ep)).To(Succeed())
		}
	})

	It("publishes the address the resolvers agree on", func() {
		create(func(rec *dnsv1alpha1.DynamicDNSRecord) {
			rec.Spec.RecordTTL = 60
			rec.Spec.Endpoint.Labels = map[string]string{"dns": "public"}
			rec.Spec.Endpoint.ProviderSpecific = []dnsv1alpha1.ProviderSpecificProperty{{Name: "aws/evaluate-target-health", Value: "false"}}
		})
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(Equal(5 * time.Minute))

		rec := getRecord()
		Expect(rec.Status.Address).To(Equal("166.113.38.187"))
		Expect(rec.Status.Endpoint).To(Equal(name))
		Expect(rec.Status.Resolvers).To(HaveLen(3))
		Expect(rec.Status.LastChangeTime).NotTo(BeNil())
		Expect(ready(rec).Status).To(Equal(metav1.ConditionTrue))
		Expect(ready(rec).Reason).To(Equal("Published"))

		ep, err := getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(ep)).To(Equal([]string{"166.113.38.187"}))
		Expect(metav1.IsControlledBy(ep, rec)).To(BeTrue())
		Expect(ep.GetLabels()).To(HaveKeyWithValue("dns", "public"))
		Expect(ep.GetLabels()).To(HaveKeyWithValue(ManagedByLabel, ManagedByValue))
		eps, _, _ := unstructured.NestedSlice(ep.Object, "spec", "endpoints")
		Expect(eps[0]).To(HaveKeyWithValue("dnsName", "lab.example.com"))
		Expect(eps[0]).To(HaveKeyWithValue("recordType", "A"))
		Expect(eps[0]).To(HaveKeyWithValue("recordTTL", BeNumerically("==", 60)))
		Expect(eps[0]).To(HaveKey("providerSpecific"))
		Expect(recorder.Events).To(BeEmpty(), "the first address isn't a change")
	})

	It("follows the address when it changes, and only when a check is due", func() {
		create(nil)
		reconcileOnce()
		Expect(lookuper.count()).To(Equal(3))

		lookuper.set(all("166.113.38.200"))
		clock = clock.Add(time.Minute)
		res := reconcileOnce()
		Expect(lookuper.count()).To(Equal(3), "no check before the interval")
		Expect(res.RequeueAfter).To(Equal(4 * time.Minute))

		clock = clock.Add(4 * time.Minute)
		reconcileOnce()
		Expect(lookuper.count()).To(Equal(6))
		rec := getRecord()
		Expect(rec.Status.Address).To(Equal("166.113.38.200"))
		Expect(rec.Status.LastChangeTime.Time).To(BeTemporally("==", clock))
		ep, err := getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(ep)).To(Equal([]string{"166.113.38.200"}))
		Expect(recorder.Events).To(Receive(ContainSubstring("AddressChanged")))
	})

	It("keeps the last address when the resolvers don't reach quorum", func() {
		create(nil)
		reconcileOnce()

		lookuper.set(map[string]string{"google": "1.2.3.4", "opendns": "5.6.7.8"})
		clock = clock.Add(5 * time.Minute)
		res := reconcileOnce()
		Expect(res.RequeueAfter).To(Equal(time.Minute))

		rec := getRecord()
		Expect(rec.Status.Address).To(Equal("166.113.38.187"))
		Expect(ready(rec).Status).To(Equal(metav1.ConditionFalse))
		Expect(ready(rec).Reason).To(Equal("NoQuorum"))
		Expect(rec.Status.Resolvers).To(ContainElement(dnsv1alpha1.ResolverObservation{Name: "cloudflare", Error: "timeout"}))
		ep, err := getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(ep)).To(Equal([]string{"166.113.38.187"}))
	})

	It("writes nothing until the resolvers first agree", func() {
		create(nil)
		lookuper.set(map[string]string{})
		reconcileOnce()
		rec := getRecord()
		Expect(rec.Status.Address).To(BeEmpty())
		Expect(ready(rec).Reason).To(Equal("NoQuorum"))
		_, err := getEndpoint()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("refuses a private address unless allowed", func() {
		create(nil)
		lookuper.set(all("100.64.12.34"))
		reconcileOnce()
		rec := getRecord()
		Expect(ready(rec).Reason).To(Equal("NotPublic"))
		Expect(rec.Status.Address).To(BeEmpty())
		_, err := getEndpoint()
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		rec.Spec.AllowPrivateAddresses = true
		Expect(k8sClient.Update(ctx, rec)).To(Succeed())
		reconcileOnce()
		Expect(getRecord().Status.Address).To(Equal("100.64.12.34"))
	})

	It("repairs an edited or deleted endpoint without asking again", func() {
		create(nil)
		reconcileOnce()
		calls := lookuper.count()

		ep, err := getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(unstructured.SetNestedSlice(ep.Object, []any{map[string]any{
			"dnsName": "lab.example.com", "recordType": "A", "targets": []any{"9.9.9.9"},
		}}, "spec", "endpoints")).To(Succeed())
		Expect(k8sClient.Update(ctx, ep)).To(Succeed())
		clock = clock.Add(time.Second)
		reconcileOnce()
		ep, err = getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(ep)).To(Equal([]string{"166.113.38.187"}))

		Expect(k8sClient.Delete(ctx, ep)).To(Succeed())
		reconcileOnce()
		ep, err = getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(ep)).To(Equal([]string{"166.113.38.187"}))
		Expect(lookuper.count()).To(Equal(calls))
	})

	It("won't take over a DNSEndpoint it doesn't control", func() {
		ep := &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{"endpoints": []any{map[string]any{
				"dnsName": "lab.example.com", "recordType": "A", "targets": []any{"1.1.1.1"},
			}}},
		}}
		ep.SetGroupVersionKind(DNSEndpointGVK)
		ep.SetNamespace(ns)
		ep.SetName(name)
		Expect(k8sClient.Create(ctx, ep)).To(Succeed())

		create(nil)
		reconcileOnce()
		rec := getRecord()
		Expect(ready(rec).Reason).To(Equal("EndpointConflict"))
		got, err := getEndpoint()
		Expect(err).NotTo(HaveOccurred())
		Expect(targets(got)).To(Equal([]string{"1.1.1.1"}))
	})

	It("uses the record's own resolvers and quorum", func() {
		create(func(rec *dnsv1alpha1.DynamicDNSRecord) {
			rec.Spec.Resolvers = []dnsv1alpha1.Resolver{
				{Name: "google", Server: "ns1.google.com", Query: "o-o.myaddr.l.google.com", Type: "TXT"},
			}
			rec.Spec.Quorum = ptr.To[int32](1)
		})
		lookuper.set(map[string]string{"google": "166.113.38.9"})
		reconcileOnce()
		Expect(lookuper.count()).To(Equal(1))
		Expect(getRecord().Status.Address).To(Equal("166.113.38.9"))
	})

	It("reports a quorum larger than the resolvers", func() {
		create(func(rec *dnsv1alpha1.DynamicDNSRecord) {
			rec.Spec.Quorum = ptr.To[int32](4)
		})
		reconcileOnce()
		Expect(lookuper.count()).To(Equal(0))
		Expect(ready(getRecord()).Reason).To(Equal("InvalidSpec"))
	})
})
