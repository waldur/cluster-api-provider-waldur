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

// The reconciler under test has a zero-value Waldur client and no Vault client,
// so any call to either would panic. These specs cover the paths that must not
// reach Waldur.
var _ = Describe("WaldurMachine Controller", func() {
	const resourceName = "test-machine"

	ctx := context.Background()
	key := types.NamespacedName{Name: resourceName, Namespace: "default"}

	newReconciler := func() *WaldurMachineReconciler {
		return &WaldurMachineReconciler{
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
		resource := &infrastructurev1beta2.WaldurMachine{
			ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
			Spec: infrastructurev1beta2.WaldurMachineSpec{
				OfferingSlug: "test-offering",
				NodeType:     infrastructurev1beta2.WorkerNode,
				Flavor:       "m1.medium",
				Image:        "ubuntu-24.04",
			},
		}
		Expect(k8sClient.Create(ctx, resource)).To(Succeed())
	})

	AfterEach(func() {
		resource := &infrastructurev1beta2.WaldurMachine{}
		if err := k8sClient.Get(ctx, key, resource); apierrors.IsNotFound(err) {
			return
		}
		controllerutil.RemoveFinalizer(resource, machineFinalizer)
		Expect(client.IgnoreNotFound(k8sClient.Update(ctx, resource))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, resource))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &infrastructurev1beta2.WaldurMachine{}))
		}).Should(BeTrue())
	})

	It("defaults the system disk size Waldur requires", func() {
		resource := &infrastructurev1beta2.WaldurMachine{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(resource.Spec.SystemDiskSize).NotTo(BeNil())
		Expect(*resource.Spec.SystemDiskSize).To(Equal(infrastructurev1beta2.DefaultSystemDiskSizeGB))
	})

	It("adds the finalizer on the first reconcile", func() {
		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))

		resource := &infrastructurev1beta2.WaldurMachine{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(resource, machineFinalizer)).To(BeTrue())
	})

	It("waits for the owner Machine before ordering a VM", func() {
		reconcileOnce() // adds the finalizer
		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))

		resource := &infrastructurev1beta2.WaldurMachine{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(resource.Status.MarketplaceResourceUuid).To(BeEmpty())
		Expect(resource.Status.Order).To(BeNil())
		Expect(resource.Spec.ProviderID).To(BeNil())
	})

	It("removes the finalizer when deleted before a VM was ordered", func() {
		reconcileOnce() // adds the finalizer

		resource := &infrastructurev1beta2.WaldurMachine{}
		Expect(k8sClient.Get(ctx, key, resource)).To(Succeed())
		Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

		Expect(reconcileOnce()).To(Equal(reconcile.Result{}))
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &infrastructurev1beta2.WaldurMachine{}))
		}).Should(BeTrue())
	})
})
