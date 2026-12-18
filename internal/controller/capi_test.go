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
	"testing"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func capiResources(version string, names ...string) *metav1.APIResourceList {
	list := &metav1.APIResourceList{GroupVersion: capiGroup + "/" + version}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list
}

func TestDetectCAPIAPIVersion(t *testing.T) {
	cases := []struct {
		name      string
		resources []*metav1.APIResourceList
		want      CAPIAPIVersion
		wantErr   bool
	}{
		{
			name:      "CAPI v1.10 serves only v1beta1",
			resources: []*metav1.APIResourceList{capiResources("v1beta1", "clusters", "machines")},
			want:      CAPIv1beta1,
		},
		{
			name: "CAPI v1.11-v1.15 serve both, v1beta2 is preferred",
			resources: []*metav1.APIResourceList{
				capiResources("v1beta1", "clusters", "machines"),
				capiResources("v1beta2", "clusters", "machines"),
			},
			want: CAPIv1beta2,
		},
		{
			name:      "CAPI v1.16+ serves only v1beta2",
			resources: []*metav1.APIResourceList{capiResources("v1beta2", "clusters", "machines")},
			want:      CAPIv1beta2,
		},
		{
			name: "a version without machines is skipped",
			resources: []*metav1.APIResourceList{
				capiResources("v1beta1", "clusters", "machines"),
				capiResources("v1beta2", "clusters"),
			},
			want: CAPIv1beta1,
		},
		{
			name:    "CAPI core not installed",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dc := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: tc.resources}}
			got, err := DetectCAPIAPIVersion(context.Background(), dc)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got version %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseCAPIAPIVersion(t *testing.T) {
	for _, s := range []string{"v1beta1", "v1beta2"} {
		if v, err := ParseCAPIAPIVersion(s); err != nil || string(v) != s {
			t.Fatalf("ParseCAPIAPIVersion(%q) = %q, %v", s, v, err)
		}
	}
	if _, err := ParseCAPIAPIVersion("v1"); err == nil {
		t.Fatal("expected an error for v1")
	}
}

func capiScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clusterv1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := clusterv1beta2.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestGetCAPIMachineAndCluster(t *testing.T) {
	ctx := context.Background()
	secret := "bootstrap-secret"
	labels := map[string]string{clusterv1beta1.ClusterNameLabel: "c1"}
	key := types.NamespacedName{Namespace: "ns", Name: "m1"}
	clusterKey := types.NamespacedName{Namespace: "ns", Name: "c1"}
	meta := metav1.ObjectMeta{Namespace: "ns", Name: "m1", Labels: labels}
	clusterMeta := metav1.ObjectMeta{Namespace: "ns", Name: "c1"}

	t.Run("v1beta1", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(capiScheme(t)).WithObjects(
			&clusterv1beta1.Machine{ObjectMeta: meta, Spec: clusterv1beta1.MachineSpec{
				ClusterName: "c1",
				Bootstrap:   clusterv1beta1.Bootstrap{DataSecretName: &secret},
			}},
			&clusterv1beta1.Cluster{ObjectMeta: clusterMeta, Spec: clusterv1beta1.ClusterSpec{
				InfrastructureRef: &corev1.ObjectReference{Kind: "WaldurCluster", Name: "wc1"},
			}},
		).Build()
		assertCAPIObjects(t, ctx, c, CAPIv1beta1, key, clusterKey)

		// An empty version reads v1beta1, as the controller did before detection existed.
		assertCAPIObjects(t, ctx, c, "", key, clusterKey)
	})

	t.Run("v1beta2", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(capiScheme(t)).WithObjects(
			&clusterv1beta2.Machine{ObjectMeta: meta, Spec: clusterv1beta2.MachineSpec{
				ClusterName: "c1",
				Bootstrap:   clusterv1beta2.Bootstrap{DataSecretName: &secret},
			}},
			&clusterv1beta2.Cluster{ObjectMeta: clusterMeta, Spec: clusterv1beta2.ClusterSpec{
				InfrastructureRef: clusterv1beta2.ContractVersionedObjectReference{
					APIGroup: infrastructurev1beta2.GroupVersion.Group, Kind: "WaldurCluster", Name: "wc1",
				},
			}},
		).Build()
		assertCAPIObjects(t, ctx, c, CAPIv1beta2, key, clusterKey)
	})

	t.Run("v1beta1 Cluster without infrastructureRef", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(capiScheme(t)).WithObjects(
			&clusterv1beta1.Cluster{ObjectMeta: clusterMeta},
		).Build()
		cl, err := getCAPICluster(ctx, c, CAPIv1beta1, clusterKey)
		if err != nil {
			t.Fatal(err)
		}
		if cl.InfrastructureRefName != "" {
			t.Fatalf("got infrastructureRef name %q, want empty", cl.InfrastructureRefName)
		}
	})
}

func assertCAPIObjects(
	t *testing.T, ctx context.Context, c client.Reader, version CAPIAPIVersion, key, clusterKey types.NamespacedName,
) {
	t.Helper()
	m, err := getCAPIMachine(ctx, c, version, key)
	if err != nil {
		t.Fatalf("getCAPIMachine(%q): %v", version, err)
	}
	if m.ClusterName != "c1" || m.Labels[clusterv1beta1.ClusterNameLabel] != "c1" ||
		m.BootstrapDataSecretName == nil || *m.BootstrapDataSecretName != "bootstrap-secret" {
		t.Fatalf("getCAPIMachine(%q) = %+v", version, m)
	}
	cl, err := getCAPICluster(ctx, c, version, clusterKey)
	if err != nil {
		t.Fatalf("getCAPICluster(%q): %v", version, err)
	}
	if cl.InfrastructureRefName != "wc1" || cl.Namespace != "ns" {
		t.Fatalf("getCAPICluster(%q) = %+v", version, cl)
	}
}

func TestClusterReadyFollowsProvisioned(t *testing.T) {
	r := &WaldurClusterReconciler{}
	wc := &infrastructurev1beta2.WaldurCluster{
		Spec: infrastructurev1beta2.WaldurClusterSpec{
			Datacenters: []infrastructurev1beta2.DatacenterSpec{{OfferingSlug: "dc1"}},
		},
	}

	r.setReadyCondition(wc)
	if wc.Status.Ready || *wc.Status.Initialization.Provisioned {
		t.Fatal("cluster without tenants must not be ready")
	}

	wc.Status.Tenants = map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {State: waldurclient.CoreStatesOK}}
	r.setReadyCondition(wc)
	if !wc.Status.Ready || !*wc.Status.Initialization.Provisioned {
		t.Fatal("cluster with all tenants OK must be ready")
	}

	wc.Status.Tenants["dc1"] = infrastructurev1beta2.OpenStackTenant{State: waldurclient.CoreStatesERRED}
	r.setReadyCondition(wc)
	if wc.Status.Ready || *wc.Status.Initialization.Provisioned {
		t.Fatal("cluster with an erred tenant must not be ready")
	}
}

func TestMachineReadyFollowsProvisioned(t *testing.T) {
	r := &WaldurMachineReconciler{}
	wm := &infrastructurev1beta2.WaldurMachine{}

	r.setMachineReadyCondition(wm)
	if wm.Status.Ready {
		t.Fatal("machine without initialization must not be ready")
	}

	wm.Status.Initialization = &infrastructurev1beta2.WaldurMachineInitialization{Provisioned: new(false)}
	r.setMachineReadyCondition(wm)
	if wm.Status.Ready {
		t.Fatal("machine not provisioned must not be ready")
	}

	wm.Status.Initialization.Provisioned = new(true)
	r.setMachineReadyCondition(wm)
	if !wm.Status.Ready {
		t.Fatal("provisioned machine must be ready")
	}
}
