/*
Copyright 2026 OpenNode OÜ.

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

// The reconciler under test has a zero-value Waldur client, so any call to the
// Waldur API would panic. These specs cover the paths that must not reach Waldur.
var _ = Describe("WaldurCluster Controller", func() {
	const resourceName = "test-cluster"

	ctx := context.Background()
	key := types.NamespacedName{Name: resourceName, Namespace: "default"}

	newReconciler := func() *WaldurClusterReconciler {
		return &WaldurClusterReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
	}

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		result, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	BeforeEach(func() {
		resource := &infrastructurev1beta2.WaldurCluster{
			ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
			Spec: infrastructurev1beta2.WaldurClusterSpec{
				KubernetesVersion: "v1.33.0",
				Topology:          infrastructurev1beta2.SingleDatacenter,
				Datacenters: []infrastructurev1beta2.DatacenterSpec{{
					OfferingSlug: "test-offering",
					Name:         "dc1",
					OpenstackInfrastructure: infrastructurev1beta2.OpenstackInfrastructure{
						Name:         "test-tenant",
						CustomerName: "test-customer",
					},
					NodeGroups: []infrastructurev1beta2.NodeGroupSpec{{
						Type:   infrastructurev1beta2.WorkerNode,
						Flavor: "m1.medium",
						Count:  1,
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, resource)).To(Succeed())
	})

	AfterEach(func() {
		resource := &infrastructurev1beta2.WaldurCluster{}
		if err := k8sClient.Get(ctx, key, resource); apierrors.IsNotFound(err) {
			return
		}
		controllerutil.RemoveFinalizer(resource, finalizer)
		Expect(client.IgnoreNotFound(k8sClient.Update(ctx, resource))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, resource))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &infrastructurev1beta2.WaldurCluster{}))
		}).Should(BeTrue())
	})

	It("adds the finalizer on the first reconcile", func() {
		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))

		resource := &infrastructurev1beta2.WaldurCluster{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(resource, finalizer)).To(BeTrue())
	})

	It("waits for the owner Cluster before ordering tenants", func() {
		reconcileOnce() // adds the finalizer
		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))

		resource := &infrastructurev1beta2.WaldurCluster{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(resource.Status.Tenants).To(BeEmpty())
		Expect(resource.Status.Initialization).To(BeNil())
	})

	It("removes the finalizer when deleted before any tenant was ordered", func() {
		reconcileOnce() // adds the finalizer

		resource := &infrastructurev1beta2.WaldurCluster{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &infrastructurev1beta2.WaldurCluster{}))
		}).Should(BeTrue())
	})
})
