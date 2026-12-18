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

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CAPIAPIVersion is the cluster.x-k8s.io API version the controllers use to read
// CAPI core Cluster and Machine objects.
//
// CAPI core up to v1.10 serves only v1beta1. v1.11 to v1.15 serve both versions.
// From v1.16 only v1beta2 is served. The version is detected once at startup, so
// the manager must be restarted after an in-place CAPI upgrade that stops serving
// the version in use.
type CAPIAPIVersion string

const (
	CAPIv1beta1 CAPIAPIVersion = "v1beta1"
	CAPIv1beta2 CAPIAPIVersion = "v1beta2"
)

const capiGroup = "cluster.x-k8s.io"

// ParseCAPIAPIVersion validates an explicitly configured API version.
func ParseCAPIAPIVersion(s string) (CAPIAPIVersion, error) {
	switch v := CAPIAPIVersion(s); v {
	case CAPIv1beta1, CAPIv1beta2:
		return v, nil
	default:
		return "", errors.Errorf("unsupported CAPI API version %q, expected %q or %q", s, CAPIv1beta1, CAPIv1beta2)
	}
}

// groupVersionResourcesGetter is the part of the discovery client DetectCAPIAPIVersion needs.
type groupVersionResourcesGetter interface {
	ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

// DetectCAPIAPIVersion returns the newest cluster.x-k8s.io version the API server
// serves for both clusters and machines. v1beta2 is preferred when available.
func DetectCAPIAPIVersion(ctx context.Context, dc groupVersionResourcesGetter) (CAPIAPIVersion, error) {
	for _, v := range []CAPIAPIVersion{CAPIv1beta2, CAPIv1beta1} {
		resources, err := dc.ServerResourcesForGroupVersionWithContext(ctx, capiGroup+"/"+string(v))
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", errors.Wrapf(err, "unable to discover %s/%s", capiGroup, v)
		}
		var hasClusters, hasMachines bool
		for _, r := range resources.APIResources {
			switch r.Name {
			case "clusters":
				hasClusters = true
			case "machines":
				hasMachines = true
			}
		}
		if hasClusters && hasMachines {
			return v, nil
		}
	}
	return "", errors.Errorf(
		"CAPI core is not installed: %s serves neither v1beta2 nor v1beta1 clusters and machines", capiGroup)
}

// capiMachine holds the Machine fields the provider reads, independent of API version.
type capiMachine struct {
	Namespace               string
	Name                    string
	Labels                  map[string]string
	ClusterName             string
	BootstrapDataSecretName *string
}

// capiCluster holds the Cluster fields the provider reads, independent of API version.
type capiCluster struct {
	Namespace             string
	Name                  string
	InfrastructureRefName string
}

// getCAPIMachine reads a Machine through the configured API version.
// An empty version means v1beta1, which every supported CAPI release serves up to v1.15.
func getCAPIMachine(
	ctx context.Context, c client.Reader, version CAPIAPIVersion, key types.NamespacedName,
) (*capiMachine, error) {
	if version == CAPIv1beta2 {
		m := &clusterv1beta2.Machine{}
		if err := c.Get(ctx, key, m); err != nil {
			return nil, err
		}
		return &capiMachine{
			Namespace:               m.Namespace,
			Name:                    m.Name,
			Labels:                  m.Labels,
			ClusterName:             m.Spec.ClusterName,
			BootstrapDataSecretName: m.Spec.Bootstrap.DataSecretName,
		}, nil
	}
	m := &clusterv1beta1.Machine{}
	if err := c.Get(ctx, key, m); err != nil {
		return nil, err
	}
	return &capiMachine{
		Namespace:               m.Namespace,
		Name:                    m.Name,
		Labels:                  m.Labels,
		ClusterName:             m.Spec.ClusterName,
		BootstrapDataSecretName: m.Spec.Bootstrap.DataSecretName,
	}, nil
}

// getCAPICluster reads a Cluster through the configured API version.
// InfrastructureRefName is empty while the Cluster has no infrastructureRef.
func getCAPICluster(
	ctx context.Context, c client.Reader, version CAPIAPIVersion, key types.NamespacedName,
) (*capiCluster, error) {
	if version == CAPIv1beta2 {
		cl := &clusterv1beta2.Cluster{}
		if err := c.Get(ctx, key, cl); err != nil {
			return nil, err
		}
		return &capiCluster{
			Namespace:             cl.Namespace,
			Name:                  cl.Name,
			InfrastructureRefName: cl.Spec.InfrastructureRef.Name,
		}, nil
	}
	cl := &clusterv1beta1.Cluster{}
	if err := c.Get(ctx, key, cl); err != nil {
		return nil, err
	}
	out := &capiCluster{Namespace: cl.Namespace, Name: cl.Name}
	if cl.Spec.InfrastructureRef != nil {
		out.InfrastructureRefName = cl.Spec.InfrastructureRef.Name
	}
	return out, nil
}
