// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package networkpolicy_test

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	. "github.com/gardener/gardener/pkg/controller/networkpolicy"
	. "github.com/gardener/gardener/pkg/utils/test/matchers"
)

type fakeResolver struct{ synced bool }

func (f *fakeResolver) HasSynced() bool                 { return f.synced }
func (f *fakeResolver) Subset() []corev1.EndpointSubset { return nil }

var _ = Describe("Reconciler", func() {
	const (
		namespaceName = "garden"
		prefix        = "gardener.cloud--"
		originKey     = "resources.gardener.cloud/origin"
		descKey       = "gardener.cloud/description"
	)

	var (
		ctx        = context.Background()
		fakeClient client.Client
		reconciler *Reconciler
		resolver   *fakeResolver

		// getHook is called for every Get of a NetworkPolicy, before the actual Get. It allows simulating concurrent
		// changes, e.g., a takeover by a ManagedResource.
		getHook func(c client.WithWatch, key client.ObjectKey, getCall int)
		getCall map[string]int
		// patchHook is called for every Patch, before the actual Patch.
		patchHook func(c client.WithWatch, obj client.Object)

		managedResourceSpec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"owner": "managed-resource"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		}
	)

	BeforeEach(func() {
		getHook, getCall, patchHook = nil, map[string]int{}, nil
		resolver = &fakeResolver{synced: true}

		fakeClient = fakeclient.NewClientBuilder().
			WithScheme(kubernetes.SeedScheme).
			WithObjects(
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: namespaceName, Labels: map[string]string{corev1.LabelMetadataName: namespaceName}},
					Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Labels: map[string]string{corev1.LabelMetadataName: "foo"}},
					Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
				},
				&corev1.Endpoints{
					ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: corev1.NamespaceDefault},
					Subsets:    []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "10.0.0.1"}}, Ports: []corev1.EndpointPort{{Port: 443}}}},
				},
			).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*networkingv1.NetworkPolicy); ok && getHook != nil {
						getCall[key.Name]++
						getHook(c, key, getCall[key.Name])
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if patchHook != nil {
						patchHook(c, obj)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		reconciler = &Reconciler{
			RuntimeClient: fakeClient,
			Resolver:      resolver,
			RuntimeNetworks: RuntimeNetworkConfig{
				IPFamilies: []gardencorev1beta1.IPFamily{gardencorev1beta1.IPFamilyIPv4},
				Pods:       []string{"10.2.0.0/16"},
				Services:   []string{"10.1.0.0/16"},
				Nodes:      []string{"10.0.0.0/16"},
			},
		}
	})

	reconcileNamespace := func(name string) error {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		return err
	}

	get := func(namespace, name string) *networkingv1.NetworkPolicy {
		networkPolicy := &networkingv1.NetworkPolicy{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, networkPolicy)).To(Succeed())
		return networkPolicy
	}

	// createLegacyCopy creates an unprefixed NetworkPolicy with the same spec and description as the given one, i.e.,
	// what a previous Gardener version created.
	createLegacyCopy := func(of *networkingv1.NetworkPolicy, mutate func(*networkingv1.NetworkPolicy)) *networkingv1.NetworkPolicy {
		legacy := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   of.Namespace,
				Name:        strings.TrimPrefix(of.Name, prefix),
				Annotations: map[string]string{descKey: of.Annotations[descKey]},
			},
			Spec: *of.Spec.DeepCopy(),
		}
		if mutate != nil {
			mutate(legacy)
		}
		Expect(fakeClient.Create(ctx, legacy)).To(Succeed())
		return legacy
	}

	// takeOver simulates gardener-resource-manager taking over the NetworkPolicy for a ManagedResource.
	takeOver := func(c client.Client, key client.ObjectKey) {
		networkPolicy := &networkingv1.NetworkPolicy{}
		ExpectWithOffset(1, c.Get(ctx, key, networkPolicy)).To(Succeed())
		metav1.SetMetaDataAnnotation(&networkPolicy.ObjectMeta, originKey, "shoot--foo--bar/shoot-core-system")
		networkPolicy.Spec = managedResourceSpec
		ExpectWithOffset(1, c.Update(ctx, networkPolicy)).To(Succeed())
	}

	Describe("legacy NetworkPolicies", func() {
		It("should delete the legacy NetworkPolicy if it is an exact copy of its replacement", func() {
			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			legacy := createLegacyCopy(get(namespaceName, prefix+"deny-all"), nil)

			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(BeNotFoundError())
		})

		DescribeTable("should keep the legacy NetworkPolicy if it cannot be proven to be created by Gardener",
			func(mutate func(*networkingv1.NetworkPolicy)) {
				Expect(reconcileNamespace(namespaceName)).To(Succeed())
				legacy := createLegacyCopy(get(namespaceName, prefix+"deny-all"), mutate)

				Expect(reconcileNamespace(namespaceName)).To(Succeed())
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
			},
			Entry("user description", func(np *networkingv1.NetworkPolicy) {
				np.Annotations[descKey] = "User policy protecting this application namespace"
			}),
			Entry("no description", func(np *networkingv1.NetworkPolicy) { delete(np.Annotations, descKey) }),
			Entry("different spec", func(np *networkingv1.NetworkPolicy) {
				np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			}),
			Entry("owner reference", func(np *networkingv1.NetworkPolicy) {
				np.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "1"}}
			}),
			Entry("managed by a ManagedResource", func(np *networkingv1.NetworkPolicy) { np.Annotations[originKey] = "foo" }),
		)

		It("should keep a Gardener-looking legacy NetworkPolicy in a namespace without replacement", func() {
			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			legacy := createLegacyCopy(get(namespaceName, prefix+"deny-all"), func(np *networkingv1.NetworkPolicy) { np.Namespace = "foo" })

			Expect(reconcileNamespace("foo")).To(Succeed())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
		})

		It("should keep the legacy NetworkPolicy while its replacement is terminating", func() {
			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			replacement := get(namespaceName, prefix+"deny-all")
			legacy := createLegacyCopy(replacement, nil)

			By("Mark the replacement as terminating")
			replacement.Finalizers = []string{"test/finalizer"}
			Expect(fakeClient.Update(ctx, replacement)).To(Succeed())
			Expect(fakeClient.Delete(ctx, replacement)).To(Succeed())

			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
			Expect(get(namespaceName, replacement.Name).DeletionTimestamp).NotTo(BeNil())

			By("Release the replacement and reconcile again")
			replacement = get(namespaceName, replacement.Name)
			replacement.Finalizers = nil
			Expect(fakeClient.Update(ctx, replacement)).To(Succeed())

			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			Expect(get(namespaceName, replacement.Name).DeletionTimestamp).To(BeNil())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(BeNotFoundError())
		})

		It("should keep the legacy NetworkPolicy if the update of its replacement was deferred", func() {
			Expect(reconcileNamespace(namespaceName)).To(Succeed())

			By("Make the replacement stale and create a legacy copy of it")
			replacement := get(namespaceName, prefix+"allow-to-runtime-apiserver")
			replacement.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.1/32"}}}}}
			Expect(fakeClient.Update(ctx, replacement)).To(Succeed())
			legacy := createLegacyCopy(replacement, nil)

			resolver.synced = false
			Expect(reconcileNamespace(namespaceName)).To(Succeed())

			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
			Expect(get(namespaceName, replacement.Name).ResourceVersion).To(Equal(replacement.ResourceVersion))
		})
	})

	Describe("NetworkPolicies managed by a ManagedResource", func() {
		var key client.ObjectKey

		BeforeEach(func() {
			key = client.ObjectKey{Namespace: namespaceName, Name: prefix + "deny-all"}
		})

		JustBeforeEach(func() {
			By("Create a stale replacement so that the reconciler needs to patch it")
			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			replacement := get(key.Namespace, key.Name)
			replacement.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			Expect(fakeClient.Update(ctx, replacement)).To(Succeed())
			createLegacyCopy(replacement, nil)
		})

		It("should not delete it in a namespace without matching labels", func() {
			Expect(fakeClient.Create(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "foo", Name: key.Name, Annotations: map[string]string{originKey: "foo"}}})).To(Succeed())

			Expect(reconcileNamespace("foo")).To(Succeed())
			get("foo", key.Name)
		})

		It("should not overwrite it if it is taken over before the read for the patch", func() {
			getHook = func(c client.WithWatch, k client.ObjectKey, call int) {
				// The 2nd Get is the one of GetAndCreateOrMergePatch, i.e., the object which the mutation is applied to.
				if k == key && call == 2 {
					takeOver(c, k)
				}
			}

			Expect(reconcileNamespace(namespaceName)).To(Succeed())
			Expect(get(key.Namespace, key.Name).Spec).To(Equal(managedResourceSpec))
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: "deny-all"}, &networkingv1.NetworkPolicy{})).To(Succeed(), "legacy must be kept")
		})

		It("should not overwrite it if it is taken over after the read for the patch", func() {
			patchHook = func(c client.WithWatch, obj client.Object) {
				if client.ObjectKeyFromObject(obj) == key {
					takeOver(c, key)
				}
			}

			err := reconcileNamespace(namespaceName)
			Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a conflict error, got %v", err)
			Expect(get(key.Namespace, key.Name).Spec).To(Equal(managedResourceSpec))
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: "deny-all"}, &networkingv1.NetworkPolicy{})).To(Succeed(), "legacy must be kept")
		})
	})
})
