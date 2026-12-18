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
	"fmt"
	"time"

	"github.com/google/uuid"
	openapitypes "github.com/oapi-codegen/runtime/types"
	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	vaultpkg "github.com/waldur/cluster-api-provider-waldur/internal/vault"
	waldurclient "github.com/waldur/go-client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const machineFinalizer = "waldurmachine.infrastructure.cluster.waldur.com/finalizer"

var (
	errBootstrapNotReady = errors.New("bootstrap secret not ready")
	errTenantNotReady    = errors.New("tenant not ready")
)

// ptrStr safely dereferences a *string for logging; returns "<nil>" if nil.
func ptrStr(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func ptrUUID(u *openapitypes.UUID) string {
	if u == nil {
		return "<nil>"
	}
	return u.String()
}

// WaldurMachineReconciler reconciles a WaldurMachine object
type WaldurMachineReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Waldur waldurclient.ClientWithResponses
	// VaultClient is optional. When non-nil the controller strips the RKE2 join token
	// from the bootstrap cloud-init, writes it to Vault, and injects a Vault pull script
	// so the token never appears in Waldur's user_data store.
	VaultClient vaultpkg.Client
	// BaseTemplate is the static OS cloud-init base (disk setup, sysctl, packages).
	// Loaded from a ConfigMap at startup. May be nil — only bootstrap + Vault sections
	// are used in that case.
	BaseTemplate []byte
	// OperatorNamespace is the namespace the controller manager runs in, used to look up
	// the vault-config Secret.
	OperatorNamespace string
	// CAPIVersion is the cluster.x-k8s.io API version used to read Machine and Cluster
	// objects, detected at startup. Empty means v1beta1.
	CAPIVersion CAPIAPIVersion
	// APIReader reads from the API server without the manager's cache. It confirms that no
	// VM was ordered yet right before ordering one (see getLatest). Nil falls back to Client.
	APIReader client.Reader
}

func (r *WaldurMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var waldurMachine infrastructurev1beta2.WaldurMachine
	if err := r.Get(ctx, req.NamespacedName, &waldurMachine); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	log.Info("Reconciling WaldurMachine", "machine", waldurMachine.Name, "deleting", !waldurMachine.DeletionTimestamp.IsZero())

	if !waldurMachine.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &waldurMachine)
	}

	if !controllerutil.ContainsFinalizer(&waldurMachine, machineFinalizer) {
		log.Info("Adding finalizer", "machine", waldurMachine.Name)
		controllerutil.AddFinalizer(&waldurMachine, machineFinalizer)
		if err := r.Update(ctx, &waldurMachine); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to add finalizer")
		}
		return ctrl.Result{}, nil
	}

	// Get the owner Machine via ownerReferences (avoids util.GetOwnerMachine which uses v1beta2).
	var machineName string
	for _, ref := range waldurMachine.OwnerReferences {
		if ref.Kind == "Machine" {
			machineName = ref.Name
			break
		}
	}
	if machineName == "" {
		log.Info("Waiting for Machine Controller to set OwnerRef on WaldurMachine")
		return ctrl.Result{}, nil
	}
	machineKey := types.NamespacedName{Namespace: waldurMachine.Namespace, Name: machineName}
	machine, err := getCAPIMachine(ctx, r.Client, r.CAPIVersion, machineKey)
	if err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "unable to get owner Machine through %s/%s", capiGroup, r.capiVersion())
	}

	// Get the owner Cluster via label (avoids util.GetClusterFromMetadata which uses v1beta2).
	clusterName := machine.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		log.Info("Waiting for Cluster to be set on Machine")
		return ctrl.Result{}, nil
	}
	clusterKey := types.NamespacedName{Namespace: machine.Namespace, Name: clusterName}
	cluster, err := getCAPICluster(ctx, r.Client, r.CAPIVersion, clusterKey)
	if err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "unable to get Cluster through %s/%s", capiGroup, r.capiVersion())
	}
	if cluster.InfrastructureRefName == "" {
		log.Info("Waiting for infrastructureRef to be set on Cluster", "cluster", cluster.Name)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Get the WaldurCluster from the Cluster's infrastructureRef
	waldurCluster := &infrastructurev1beta2.WaldurCluster{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      cluster.InfrastructureRefName,
		Namespace: cluster.Namespace,
	}, waldurCluster); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "unable to get WaldurCluster")
	}

	base := waldurMachine.DeepCopy()

	if waldurMachine.Status.MarketplaceResourceUuid == "" {
		// Before ordering a VM, confirm without the cache that it was not ordered already.
		waiting, err := r.vmOrderedSinceCache(ctx, req.NamespacedName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if waiting {
			return ctrl.Result{RequeueAfter: cacheCatchUpDelay}, nil
		}
		if err := r.createVM(ctx, machine, &waldurMachine, waldurCluster); err != nil {
			if errors.Is(err, errBootstrapNotReady) {
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
			if errors.Is(err, errTenantNotReady) {
				log.Info("Waiting for tenant", "machine", waldurMachine.Name, "reason", err.Error())
				return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
			}
			// No early return: the status patch below records the VaultConfigReady condition.
			if errors.Is(err, errVaultConfigNotFound) {
				log.Info("Waiting for the vault-config Secret", "machine", waldurMachine.Name, "reason", err.Error())
			} else {
				log.Error(err, "Unable to create VM", "machine", waldurMachine.Name)
			}
		}
	} else {
		if err := r.refreshVM(ctx, &waldurMachine); err != nil {
			log.Error(err, "Unable to refresh VM", "machine", waldurMachine.Name)
		}
	}

	// Set ProviderID on spec once VM is running
	if waldurMachine.Status.State == waldurclient.CoreStatesOK &&
		waldurMachine.Spec.ProviderID == nil &&
		waldurMachine.Status.VmUuid != nil {
		providerID := fmt.Sprintf("waldur://%s", *waldurMachine.Status.VmUuid)
		waldurMachine.Spec.ProviderID = &providerID
		if err := r.Patch(ctx, &waldurMachine, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to patch providerID")
		}
		base = waldurMachine.DeepCopy()
	}

	r.setMachineReadyCondition(&waldurMachine)

	if err := r.Status().Patch(ctx, &waldurMachine, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "couldn't patch status for machine %q", waldurMachine.Name)
	}

	// A running VM, or one whose creation order failed, changes only when someone acts.
	// An erred creation order can be retried, so it is looked at more often.
	if waldurMachine.Status.State == waldurclient.CoreStatesOK {
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}
	if isCreateOrderFailed(waldurMachine.Status.Order) {
		if waldurMachine.Status.Order.State == waldurclient.OrderStateErred {
			return ctrl.Result{RequeueAfter: erredCreateRecheck}, nil
		}
		return ctrl.Result{RequeueAfter: finalCreateRecheck}, nil
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

func (r *WaldurMachineReconciler) createVM(ctx context.Context, machine *capiMachine, waldurMachine *infrastructurev1beta2.WaldurMachine, waldurCluster *infrastructurev1beta2.WaldurCluster) error {
	log := logf.FromContext(ctx)

	// Check the tenant before touching Vault: a SecretID minted (or an RKE2 token written)
	// for an order that cannot be placed yet would stay valid until its TTL, one per retry.
	tenant, err := readyTenant(waldurMachine, waldurCluster)
	if err != nil {
		return err
	}
	// Also before Vault: a VM that was ordered but not recorded in the status (a failed
	// status write, an uncertain order) is adopted, and gets no second VM or SecretID.
	if adopted, err := r.adoptExistingVM(ctx, waldurMachine, tenant); err != nil || adopted {
		return err
	}

	var userData *string
	var vaultSecretID, vaultRoleName string

	if waldurMachine.Spec.UserDataTemplateRef != nil {
		// User data template: takes priority over every provider-level setting below, and
		// needs no bootstrap data.
		ud, sid, roleName, err := r.buildUserDataFromTemplate(ctx, machine, waldurMachine)
		if err != nil {
			return err
		}
		userData = &ud
		vaultSecretID = sid
		vaultRoleName = roleName
	} else if r.VaultClient != nil {
		vaultConfigSecret, err := r.readVaultConfigSecret(ctx, waldurMachine, machine.ClusterName)
		if err != nil {
			return err
		}

		if hasRancherFields(vaultConfigSecret) {
			// Rancher-system-agent path — no bootstrap gate needed.
			// Crossplane already wrote the registration token to Vault.
			log.Info("Using rancher-system-agent cloud-init path", "machine", waldurMachine.Name)
			ud, sid, roleName, err := r.buildUserDataWithRancherAgent(ctx, machine, waldurMachine, vaultConfigSecret)
			if err != nil {
				return err
			}
			userData = &ud
			vaultSecretID = sid
			vaultRoleName = roleName
		} else {
			// RKE2 bootstrap path — gate on bootstrap Secret from RKE2 bootstrap provider.
			if machine.BootstrapDataSecretName == nil {
				log.Info("Waiting for bootstrap secret", "machine", waldurMachine.Name)
				return errBootstrapNotReady
			}
			bootstrapSecret := &corev1.Secret{}
			if err := r.Get(ctx, types.NamespacedName{
				Namespace: machine.Namespace,
				Name:      *machine.BootstrapDataSecretName,
			}, bootstrapSecret); err != nil {
				return errors.Wrap(err, "failed to fetch bootstrap secret")
			}
			ud, sid, roleName, err := r.buildUserDataWithVault(ctx, bootstrapSecret.Data["value"], vaultConfigSecret)
			if err != nil {
				return err
			}
			userData = &ud
			vaultSecretID = sid
			vaultRoleName = roleName
		}
	} else {
		// No Vault: gate on bootstrap Secret and pass verbatim.
		// The RKE2 join token will be visible in Waldur's user_data store.
		if machine.BootstrapDataSecretName == nil {
			log.Info("Waiting for bootstrap secret", "machine", waldurMachine.Name)
			return errBootstrapNotReady
		}
		bootstrapSecret := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{
			Namespace: machine.Namespace,
			Name:      *machine.BootstrapDataSecretName,
		}, bootstrapSecret); err != nil {
			return errors.Wrap(err, "failed to fetch bootstrap secret")
		}
		ud := string(bootstrapSecret.Data["value"])
		userData = &ud
	}

	orderPayload, err := r.buildOrderPayload(ctx, waldurMachine, waldurCluster, userData)
	if err != nil {
		r.revokeSecretID(ctx, vaultRoleName, vaultSecretID)
		return err
	}

	log.Info("Submitting VM creation order", "machine", waldurMachine.Name, "offering", waldurMachine.Spec.OfferingSlug)
	order, err := submitOrder(ctx, r.Waldur, "submit VM creation order", orderPayload)
	if err != nil {
		// Revoke only when the order was certainly not created: a VM booting from an
		// uncertain order would otherwise lose the credential it needs.
		if !errors.Is(err, errOrderUncertain) {
			r.revokeSecretID(ctx, vaultRoleName, vaultSecretID)
		}
		return err
	}
	log.Info("VM creation order submitted", "machine", waldurMachine.Name, "order", order.Uuid.String(), "state", order.State)

	waldurMachine.Status.Order = &infrastructurev1beta2.WaldurOrder{
		Uuid:                    order.Uuid.String(),
		Type:                    *order.Type,
		State:                   *order.State,
		MarketplaceResourceUuid: order.MarketplaceResourceUuid.String(),
	}
	waldurMachine.Status.MarketplaceResourceUuid = order.MarketplaceResourceUuid.String()
	waldurMachine.Status.State = waldurclient.CoreStatesCREATING

	return nil
}

// vmOrderedSinceCache reports whether the API server records a VM order for the
// WaldurMachine that the cached copy lacks.
func (r *WaldurMachineReconciler) vmOrderedSinceCache(ctx context.Context, key types.NamespacedName) (bool, error) {
	latest := &infrastructurev1beta2.WaldurMachine{}
	if err := getLatest(ctx, r.APIReader, r.Client, key, latest); err != nil {
		return false, errors.Wrap(err, "unable to read the latest WaldurMachine")
	}
	if latest.Status.MarketplaceResourceUuid == "" {
		return false, nil
	}
	logf.FromContext(ctx).Info("The VM was already ordered, waiting for the cache to catch up",
		"machine", key.Name, "marketplaceResource", latest.Status.MarketplaceResourceUuid)
	return true, nil
}

// adoptExistingVM looks in the tenant's project for a live VM named after the
// WaldurMachine, and records it in the status instead of ordering another. It reports
// whether it adopted one.
func (r *WaldurMachineReconciler) adoptExistingVM(
	ctx context.Context, waldurMachine *infrastructurev1beta2.WaldurMachine, tenant infrastructurev1beta2.OpenStackTenant,
) (bool, error) {
	project, err := getProjectBySlug(ctx, r.Waldur, *tenant.ProjectSlug)
	if err != nil {
		return false, err
	}
	if project.Uuid == nil {
		return false, errors.Errorf("project %q has no UUID", *tenant.ProjectSlug)
	}
	existing, err := findLiveVM(ctx, r.Waldur, *project.Uuid, waldurMachine.Name)
	if err != nil || existing == nil {
		return false, err
	}
	logf.FromContext(ctx).Info("Adopting the VM already ordered for this machine",
		"machine", waldurMachine.Name, "marketplaceResource", existing.Uuid, "state", existing.State)
	waldurMachine.Status.MarketplaceResourceUuid = existing.Uuid
	waldurMachine.Status.MarketplaceResourceState = existing.State
	waldurMachine.Status.State = waldurclient.CoreStatesCREATING
	return true, nil
}

// buildOrderPayload resolves all Waldur API references (project, offering, flavor, image,
// security groups, subnets, volume types) and assembles the marketplace order payload.
// Extracted from createVM to keep cyclomatic complexity in check.
func (r *WaldurMachineReconciler) buildOrderPayload(
	ctx context.Context,
	waldurMachine *infrastructurev1beta2.WaldurMachine,
	waldurCluster *infrastructurev1beta2.WaldurCluster,
	userData *string,
) (waldurclient.MarketplaceOrdersCreateJSONRequestBody, error) {
	log := logf.FromContext(ctx)
	tenant, err := readyTenant(waldurMachine, waldurCluster)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, err
	}

	project, err := getProjectBySlug(ctx, r.Waldur, *tenant.ProjectSlug)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, err
	}

	parentOffering, err := getOffering(ctx, r.Waldur, waldurMachine.Spec.OfferingSlug)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get parent offering")
	}
	log.Info("[DEV] tenant offering", "name", ptrStr(parentOffering.Name), "uuid", ptrUUID(parentOffering.Uuid), "url", ptrStr(parentOffering.Url))

	subresourceOffering, err := r.getVMOffering(ctx, tenant.MarketplaceResourceUuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get VM subresource offering")
	}

	log.Info("[DEV] Subresource VM offering", "uuid", ptrUUID(subresourceOffering.Uuid))

	offering, err := getOfferingByUUID(ctx, r.Waldur, *subresourceOffering.Uuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get VM offering")
	}

	log.Info("[DEV] VM offering", "URL", offering.Url)

	tenantUuid, err := uuid.Parse(*tenant.Uuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to parse tenant UUID")
	}

	flavor, err := getFlavor(ctx, r.Waldur, parentOffering, waldurMachine.Spec.Flavor)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrapf(err, "unable to get flavor %q", waldurMachine.Spec.Flavor)
	}

	image, err := getImage(ctx, r.Waldur, parentOffering, waldurMachine.Spec.Image)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrapf(err, "unable to get image %q", waldurMachine.Spec.Image)
	}

	securityGroups, err := getTenantSecurityGroups(ctx, r.Waldur, tenantUuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get security groups")
	}
	log.Info("[DEV] security groups", "count", len(securityGroups))
	sgRequests := make([]waldurclient.OpenStackSecurityGroupHyperlinkRequest, 0, len(securityGroups))

	defaultSecGroupName := "default"
	for _, sg := range securityGroups {
		log.Info("[DEV] security group", "name", ptrStr(sg.Name), "url", ptrStr(sg.Url), "tenantName", ptrStr(sg.TenantName), "tenantUuid", ptrUUID(sg.TenantUuid))
		if sg.Url != nil && *sg.Name == defaultSecGroupName {
			sgRequests = append(sgRequests, waldurclient.OpenStackSecurityGroupHyperlinkRequest{Url: *sg.Url})
		}
	}

	subnets, err := getTenantSubnets(ctx, r.Waldur, tenantUuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get subnets")
	}
	portRequests := make([]waldurclient.OpenStackCreateInstancePortRequest, 0, len(subnets))
	for _, sn := range subnets {
		if sn.Url != nil {
			portRequests = append(portRequests, waldurclient.OpenStackCreateInstancePortRequest{Subnet: sn.Url})
		}
	}

	volumeTypes, err := getTenantVolumeTypes(ctx, r.Waldur, tenantUuid)
	if err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to get volume types")
	}

	floatingIps := []waldurclient.OpenStackCreateFloatingIPRequest{}
	rawAttrs := waldurclient.OpenStackInstanceCreateOrderAttributes{
		Name:           waldurMachine.Name,
		Flavor:         flavor.Url,
		Image:          image.Url,
		SecurityGroups: &sgRequests,
		Ports:          &portRequests,
		FloatingIps:    &floatingIps,
		UserData:       userData,
	}

	// Waldur requires a system volume size. The CRD defaults the field; the fallback
	// covers objects created before that default existed.
	systemSizeMiB := systemDiskSizeGB(waldurMachine.Spec) * 1024
	rawAttrs.SystemVolumeSize = &systemSizeMiB
	if waldurMachine.Spec.DataDiskSize != nil {
		dataSizeMiB := *waldurMachine.Spec.DataDiskSize * 1024
		rawAttrs.DataVolumeSize = &dataSizeMiB
	}
	if len(volumeTypes) > 0 && volumeTypes[0].Url != nil {
		rawAttrs.SystemVolumeType = volumeTypes[0].Url
		rawAttrs.DataVolumeType = volumeTypes[0].Url
	}

	attrs := waldurclient.OrderCreateRequest_Attributes{}
	if err := attrs.FromOpenStackInstanceCreateOrderAttributes(rawAttrs); err != nil {
		return waldurclient.MarketplaceOrdersCreateJSONRequestBody{}, errors.Wrap(err, "unable to build order attributes")
	}

	acceptingTermsOfService := true
	payload := waldurclient.MarketplaceOrdersCreateJSONRequestBody{
		Offering:                *offering.Url,
		Project:                 *project.Url,
		Attributes:              &attrs,
		AcceptingTermsOfService: &acceptingTermsOfService,
	}
	return payload, nil
}

func (r *WaldurMachineReconciler) refreshVM(ctx context.Context, waldurMachine *infrastructurev1beta2.WaldurMachine) error {
	log := logf.FromContext(ctx)

	if waldurMachine.Status.Order != nil && orderMayChange(waldurMachine.Status.Order) {
		prevOrderState := waldurMachine.Status.Order.State
		if err := refreshOrder(ctx, r.Waldur, waldurMachine.Status.Order); err != nil {
			return errors.Wrap(err, "unable to refresh order")
		}
		if waldurMachine.Status.Order.State != prevOrderState {
			log.Info("VM order state changed", "machine", waldurMachine.Name, "order", waldurMachine.Status.Order.Uuid, "state", waldurMachine.Status.Order.State)
		}
	}

	resource, err := getMarketplaceResource(ctx, r.Waldur, waldurMachine.Status.MarketplaceResourceUuid)
	if err != nil {
		return err
	}
	if resource.State != nil {
		waldurMachine.Status.MarketplaceResourceState = *resource.State
	}

	// Scope is the URL of the backend VM. nil means not yet created or already terminated.
	if resource.Scope == nil || resource.ResourceUuid == nil {
		return nil
	}

	instanceResp, err := r.Waldur.OpenstackInstancesRetrieveWithResponse(ctx, *resource.ResourceUuid, &waldurclient.OpenstackInstancesRetrieveParams{
		Field: &[]waldurclient.OpenStackInstanceFieldEnum{
			waldurclient.OpenStackInstanceFieldEnumState,
			waldurclient.OpenStackInstanceFieldEnumUuid,
		},
	})
	if err != nil {
		return errors.Wrap(err, "unable to retrieve OpenStack instance")
	}
	if instanceResp.JSON200 == nil {
		return errors.Errorf("unexpected nil instance in response (status %d)", instanceResp.StatusCode())
	}

	instance := instanceResp.JSON200
	prevState := waldurMachine.Status.State

	if instance.State != nil {
		waldurMachine.Status.State = *instance.State
	}
	if instance.Uuid != nil {
		vmUuid := instance.Uuid.String()
		waldurMachine.Status.VmUuid = &vmUuid
	}

	if waldurMachine.Status.State != prevState {
		log.Info("VM state changed", "machine", waldurMachine.Name, "state", waldurMachine.Status.State, "marketplaceResourceState", waldurMachine.Status.MarketplaceResourceState)
	}

	if waldurMachine.Status.State == waldurclient.CoreStatesOK {
		waldurMachine.Status.Initialization = &infrastructurev1beta2.WaldurMachineInitialization{Provisioned: new(true)}
	}

	return nil
}

func (r *WaldurMachineReconciler) reconcileDelete(ctx context.Context, waldurMachine *infrastructurev1beta2.WaldurMachine) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Never provisioned — nothing to clean up
	if waldurMachine.Status.MarketplaceResourceUuid == "" {
		controllerutil.RemoveFinalizer(waldurMachine, machineFinalizer)
		if err := r.Update(ctx, waldurMachine); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to remove finalizer")
		}
		return ctrl.Result{}, nil
	}

	base := waldurMachine.DeepCopy()

	// Termination in flight — poll
	if waldurMachine.Status.Order != nil &&
		waldurMachine.Status.Order.Type == waldurclient.RequestTypesTerminate &&
		!isOrderTerminal(waldurMachine.Status.Order.State) {
		if err := r.refreshVM(ctx, waldurMachine); err != nil {
			log.Error(err, "Unable to refresh VM during termination", "machine", waldurMachine.Name)
		}
		if err := r.Status().Patch(ctx, waldurMachine, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to patch status")
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	// Termination done — remove finalizer
	if waldurMachine.Status.Order != nil &&
		waldurMachine.Status.Order.Type == waldurclient.RequestTypesTerminate &&
		waldurMachine.Status.Order.State == waldurclient.OrderStateDone {
		log.Info("VM terminated, removing finalizer", "machine", waldurMachine.Name)
		controllerutil.RemoveFinalizer(waldurMachine, machineFinalizer)
		if err := r.Update(ctx, waldurMachine); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to remove finalizer")
		}
		return ctrl.Result{}, nil
	}

	// Nothing left to terminate: the VM's resource is already terminated in Waldur, for
	// example after its creation order was rejected.
	if resourceAlreadyTerminated(ctx, r.Waldur, waldurMachine.Status.MarketplaceResourceUuid) {
		log.Info("VM resource already terminated in Waldur, removing finalizer", "machine", waldurMachine.Name)
		controllerutil.RemoveFinalizer(waldurMachine, machineFinalizer)
		if err := r.Update(ctx, waldurMachine); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to remove finalizer")
		}
		return ctrl.Result{}, nil
	}

	// The last termination order failed: wait before submitting another, longer after
	// each failure, so a VM Waldur cannot delete does not get a new order every 15 s.
	if wait := terminationRetryWait(waldurMachine.Status.Order, &waldurMachine.Status.TerminationFailures,
		&waldurMachine.Status.TerminationFailedAt, time.Now()); wait > 0 {
		msg := terminationFailedMessage(waldurMachine.Status.Order, waldurMachine.Status.TerminationFailures,
			waldurMachine.Status.TerminationFailedAt)
		log.Info("VM termination failed, waiting before retrying", "machine", waldurMachine.Name, "reason", msg)
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type: "Deleting", Status: metav1.ConditionTrue, Reason: "TerminationFailed", Message: "The " + msg,
		})
		if err := r.Status().Patch(ctx, waldurMachine, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "unable to patch status")
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	// Stop the VM before termination if it is running.
	if waldurMachine.Status.VmUuid != nil {
		vmUUID, err := uuid.Parse(*waldurMachine.Status.VmUuid)
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "invalid VM UUID")
		}
		stopping, err := stopVMBeforeTermination(ctx, r.Waldur, vmUUID)
		if err != nil {
			return ctrl.Result{}, err
		}
		if stopping {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
	}

	// Submit termination order
	log.Info("Submitting VM termination order", "machine", waldurMachine.Name)
	order, err := submitTerminationOrder(ctx, r.Waldur, waldurMachine.Status.MarketplaceResourceUuid)
	if err != nil {
		log.Error(err, "Unable to submit VM termination order", "machine", waldurMachine.Name)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	log.Info("VM termination order submitted", "machine", waldurMachine.Name, "order", order.Uuid)

	waldurMachine.Status.Order = order
	waldurMachine.Status.TerminationFailedAt = nil
	meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
		Type: "Deleting", Status: metav1.ConditionTrue, Reason: "Terminating",
		Message: "Termination order " + order.Uuid + " submitted",
	})
	if err := r.Status().Patch(ctx, waldurMachine, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "unable to patch status")
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

// stopVMBeforeTermination asks Waldur to stop a running VM, and reports whether the caller
// should wait before terminating it. Waldur terminates only a VM that is OK or ERRED:
//
//   - OK and ACTIVE: stop it, and wait for the stop.
//   - OK in any other runtime state, or ERRED (its creation failed, say): terminate it now.
//   - Anything else, such as UPDATING while a stop runs: wait, without asking again.
//
// A stop Waldur refuses is not repeated, or the machine would never be deleted.
func stopVMBeforeTermination(
	ctx context.Context, waldur waldurclient.ClientWithResponses, vmUUID uuid.UUID,
) (bool, error) {
	log := logf.FromContext(ctx)
	resp, err := waldur.OpenstackInstancesRetrieveWithResponse(ctx, vmUUID, &waldurclient.OpenstackInstancesRetrieveParams{
		Field: &[]waldurclient.OpenStackInstanceFieldEnum{
			waldurclient.OpenStackInstanceFieldEnumState,
			waldurclient.OpenStackInstanceFieldEnumRuntimeState,
		},
	})
	if err != nil {
		return false, errors.Wrap(err, "unable to retrieve VM state")
	}
	vm := resp.JSON200
	if vm == nil || vm.State == nil {
		return false, nil
	}
	switch *vm.State {
	case waldurclient.CoreStatesERRED:
		return false, nil
	case waldurclient.CoreStatesOK:
		if vm.RuntimeState == nil || *vm.RuntimeState != "ACTIVE" {
			return false, nil
		}
	default:
		log.Info("Waiting for the VM to settle before termination", "vm", vmUUID, "state", *vm.State)
		return true, nil
	}
	log.Info("Stopping VM before termination", "vm", vmUUID)
	stopResp, err := waldur.OpenstackInstancesStopWithResponse(ctx, vmUUID)
	if err != nil {
		return false, errors.Wrap(err, "unable to stop VM")
	}
	if code := stopResp.StatusCode(); code >= 400 && code < 500 {
		log.Info("Waldur refused to stop the VM; terminating it as it is", "vm", vmUUID, "status", code)
		return false, nil
	}
	if stopResp.StatusCode() >= 500 {
		log.Info("Stop request failed, will retry", "vm", vmUUID, "status", stopResp.StatusCode())
	}
	return true, nil
}

// VaultConfigReadyCondition reports whether the WaldurMachine's cluster has its
// vault-config Secret, on every path that reads it.
const VaultConfigReadyCondition = "VaultConfigReady"

// errVaultConfigNotFound marks a machine whose cluster has no vault-config Secret. Nothing
// is minted for it; the reconcile looks again until the Secret exists.
var errVaultConfigNotFound = errors.New("vault-config Secret not found")

// vaultConfigSecretName is the name of the Secret, in the controller's namespace, that holds
// the Vault settings of the cluster `cluster` in namespace `namespace`.
//
// A cluster's name is unique only within its namespace, so the name carries both: keyed by
// the cluster's name alone, a cluster of the same name in another namespace would get the
// first one's node AppRole. The dot keeps the key unambiguous: namespace names cannot
// contain one, so the first dot always ends the namespace, whereas with a hyphen
// "team-a" + "prod" and "team" + "a-prod" would share a Secret.
func vaultConfigSecretName(namespace, cluster string) string {
	return "vault-config-" + namespace + "." + cluster
}

// readVaultConfigSecret fetches the vault-config Secret of the machine's cluster from the
// operator namespace, and reports the outcome in the VaultConfigReady condition.
func (r *WaldurMachineReconciler) readVaultConfigSecret(
	ctx context.Context, waldurMachine *infrastructurev1beta2.WaldurMachine, clusterName string,
) (*corev1.Secret, error) {
	secretName := vaultConfigSecretName(waldurMachine.Namespace, clusterName)
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: r.OperatorNamespace, Name: secretName}, secret)
	switch {
	case err == nil:
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type: VaultConfigReadyCondition, Status: metav1.ConditionTrue, Reason: "Found",
			Message: fmt.Sprintf("Using Secret %s/%s", r.OperatorNamespace, secretName),
		})
		return secret, nil
	case apierrors.IsNotFound(err):
		msg := fmt.Sprintf("Secret %s/%s, with the Vault settings of cluster %s/%s, does not exist",
			r.OperatorNamespace, secretName, waldurMachine.Namespace, clusterName)
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type: VaultConfigReadyCondition, Status: metav1.ConditionFalse, Reason: "NotFound", Message: msg,
		})
		return nil, errors.Wrap(errVaultConfigNotFound, msg)
	default:
		return nil, errors.Wrapf(err, "failed to fetch vault config secret %q", secretName)
	}
}

// hasRancherFields reports whether the vault-config Secret contains the Rancher-path fields,
// indicating the rancher-system-agent provisioning path should be used.
func hasRancherFields(secret *corev1.Secret) bool {
	_, hasURL := secret.Data["rancher_url"]
	return hasURL
}

// buildUserDataWithRancherAgent generates cloud-init for a VM that uses rancher-system-agent
// to join the cluster. Crossplane already wrote the Rancher registration token to Vault —
// the controller only generates a per-VM AppRole secret_id and embeds the path in cloud-init.
//
// Returns (userData, secretID, roleName, err).
func (r *WaldurMachineReconciler) buildUserDataWithRancherAgent(ctx context.Context, machine *capiMachine, waldurMachine *infrastructurev1beta2.WaldurMachine, vaultConfigSecret *corev1.Secret) (userData, secretID, roleName string, err error) {
	log := logf.FromContext(ctx)

	vaultAddr := string(vaultConfigSecret.Data["vault_addr"])
	roleName = string(vaultConfigSecret.Data["role_name"])
	roleID := string(vaultConfigSecret.Data["role_id"])
	rancherURL := string(vaultConfigSecret.Data["rancher_url"])
	secretPath := string(vaultConfigSecret.Data["rancher_vault_secret_path"])
	if secretPath == "" {
		secretPath = fmt.Sprintf("secret/data/haldus.k8s.riigipilv.ee/rancher/%s", machine.ClusterName)
	}

	log.Info("Generating rancher-system-agent cloud-init", "machine", waldurMachine.Name, "roleName", roleName, "vaultPath", secretPath)

	secretID, err = r.VaultClient.GenerateSecretID(ctx, roleName)
	if err != nil {
		return "", "", "", errors.Wrap(err, "failed to generate Vault secret_id")
	}

	userData, err = BuildRancherAgentUserData(RancherAgentInput{
		StaticCloudInit: r.BaseTemplate,
		VaultParams: RancherVaultParams{
			Addr:       vaultAddr,
			SecretPath: secretPath,
			RoleID:     roleID,
			SecretID:   secretID,
		},
		RancherURL: rancherURL,
		NodeType:   waldurMachine.Spec.NodeType,
	})
	if err != nil {
		_ = r.VaultClient.RevokeSecretID(ctx, roleName, secretID)
		return "", "", "", errors.Wrap(err, "failed to build rancher-agent cloud-init")
	}

	return userData, secretID, roleName, nil
}

// buildUserDataWithVault strips the RKE2 join token from the bootstrap cloud-init,
// stores it in Vault (idempotent — first node writes, rest skip), generates a
// single-use AppRole secret_id for this node, and returns the merged cloud-init
// that fetches the token at boot via a Vault pull script.
//
// Returns (userData, secretID, roleName, err). The caller must call
// VaultClient.RevokeSecretID(roleName, secretID) if the VM creation order fails,
// to avoid leaving dangling credentials in Vault.
func (r *WaldurMachineReconciler) buildUserDataWithVault(ctx context.Context, rawCloudInit []byte, vaultConfigSecret *corev1.Secret) (userData, secretID, roleName string, err error) {
	log := logf.FromContext(ctx)

	sanitisedCI, rke2Token, err := stripRKE2Token(rawCloudInit)
	if err != nil {
		return "", "", "", errors.Wrap(err, "failed to strip RKE2 token from bootstrap cloud-init")
	}

	vaultAddr := string(vaultConfigSecret.Data["vault_addr"])
	secretPath := string(vaultConfigSecret.Data["vault_secret_path"])
	roleName = string(vaultConfigSecret.Data["role_name"])
	roleID := string(vaultConfigSecret.Data["role_id"])

	// Idempotent: the first node writes the token; subsequent nodes skip the write.
	exists, err := r.VaultClient.SecretExists(ctx, secretPath)
	if err != nil {
		return "", "", "", errors.Wrap(err, "failed to check if RKE2 token exists in Vault")
	}
	if !exists {
		log.Info("Writing RKE2 token to Vault", "path", secretPath)
		if err := r.VaultClient.WriteSecret(ctx, secretPath, map[string]string{"token": rke2Token}); err != nil {
			return "", "", "", errors.Wrap(err, "failed to write RKE2 token to Vault")
		}
	} else {
		log.Info("RKE2 token already in Vault, skipping write", "path", secretPath)
	}

	secretID, err = r.VaultClient.GenerateSecretID(ctx, roleName)
	if err != nil {
		return "", "", "", errors.Wrap(err, "failed to generate Vault secret_id")
	}

	userData, err = mergeCloudInit(MergeInput{
		BootstrapCloudInit: sanitisedCI,
		StaticCloudInit:    r.BaseTemplate,
		VaultParams: VaultParams{
			Addr:       vaultAddr,
			SecretPath: secretPath,
			RoleID:     roleID,
			SecretID:   secretID,
		},
	})
	if err != nil {
		_ = r.VaultClient.RevokeSecretID(ctx, roleName, secretID)
		return "", "", "", errors.Wrap(err, "failed to merge cloud-init")
	}

	return userData, secretID, roleName, nil
}

func (r *WaldurMachineReconciler) getVMOffering(ctx context.Context, tenantMarketplaceUuid string) (*waldurclient.SubresourceOffering, error) {
	tenantMPUuid, err := uuid.Parse(tenantMarketplaceUuid)
	if err != nil {
		return nil, err
	}

	offeringsResponse, err := r.Waldur.MarketplaceResourcesOfferingForSubresourcesListWithResponse(ctx, tenantMPUuid)

	if err != nil {
		return nil, err
	}

	offerings, err := decoded("list subresource offerings of "+tenantMPUuid.String(), offeringsResponse, 200,
		offeringsResponse.Body, offeringsResponse.JSON200)
	if err != nil {
		return nil, err
	}

	for _, offering := range *offerings {
		if *offering.Type == "OpenStack.Instance" {
			return &offering, nil
		}
	}

	return nil, errors.Errorf("Unable to find a VM offering for the marketplace resource offering %s, list is empty", tenantMPUuid)
}

// systemDiskSizeGB returns the machine's system disk size in GB, or the default.
func systemDiskSizeGB(spec infrastructurev1beta2.WaldurMachineSpec) int {
	if spec.SystemDiskSize != nil {
		return *spec.SystemDiskSize
	}
	return infrastructurev1beta2.DefaultSystemDiskSizeGB
}

// readyTenant returns the tenant the machine's VM goes into, or an error wrapping
// errTenantNotReady while that tenant cannot take a VM order yet.
func readyTenant(
	waldurMachine *infrastructurev1beta2.WaldurMachine, waldurCluster *infrastructurev1beta2.WaldurCluster,
) (infrastructurev1beta2.OpenStackTenant, error) {
	slug := waldurMachine.Spec.OfferingSlug
	tenant, ok := waldurCluster.Status.Tenants[slug]
	switch {
	case !ok:
		return tenant, errors.Wrapf(errTenantNotReady, "tenant for offering %q not found in WaldurCluster status", slug)
	case tenant.MarketplaceResourceState != waldurclient.ResourceStateOK:
		return tenant, errors.Wrapf(errTenantNotReady, "tenant for offering %q is not ready (state: %s)",
			slug, tenant.MarketplaceResourceState)
	case tenant.ProjectSlug == nil:
		return tenant, errors.Wrapf(errTenantNotReady, "tenant for offering %q has no project slug", slug)
	case tenant.Uuid == nil:
		return tenant, errors.Wrapf(errTenantNotReady, "tenant for offering %q has no UUID yet", slug)
	case !limitsCoverMachine(tenant, waldurMachine.Name):
		return tenant, errors.Wrapf(errTenantNotReady,
			"the limits of the tenant for offering %q do not cover this machine yet; "+
				"the WaldurCluster's TenantLimitsReady condition says why", slug)
	}
	return tenant, nil
}

// revokeSecretID destroys a SecretID minted for an order that was not placed, so it
// cannot be used to read the cluster's join or registration token. A no-op without one.
func (r *WaldurMachineReconciler) revokeSecretID(ctx context.Context, roleName, secretID string) {
	if r.VaultClient == nil || secretID == "" {
		return
	}
	if err := r.VaultClient.RevokeSecretID(ctx, roleName, secretID); err != nil {
		logf.FromContext(ctx).Error(err, "Unable to revoke Vault secret_id; it stays valid until its TTL", "role", roleName)
	}
}

// capiVersion returns the configured API version, defaulting to v1beta1.
func (r *WaldurMachineReconciler) capiVersion() CAPIAPIVersion {
	if r.CAPIVersion == "" {
		return CAPIv1beta1
	}
	return r.CAPIVersion
}

func (r *WaldurMachineReconciler) setMachineReadyCondition(waldurMachine *infrastructurev1beta2.WaldurMachine) {
	// status.ready is the v1beta1 contract flag (CAPI core <= v1.10 reads only this);
	// status.initialization.provisioned is the v1beta2 one. Keep them in step.
	waldurMachine.Status.Ready = waldurMachine.Status.Initialization != nil &&
		waldurMachine.Status.Initialization.Provisioned != nil &&
		*waldurMachine.Status.Initialization.Provisioned

	order := waldurMachine.Status.Order
	switch {
	case waldurMachine.Status.State == waldurclient.CoreStatesOK:
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "Provisioned",
			Message: "VM is running",
		})
	// A rejected or canceled order leaves no VM in any state: without this the machine
	// would show as being provisioned forever.
	case isCreateOrderFailed(order):
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "ProvisioningFailed",
			Message: fmt.Sprintf("The VM's creation order %s is %s", order.Uuid, order.State),
		})
	case waldurMachine.Status.State == waldurclient.CoreStatesERRED:
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "ProvisioningFailed",
			Message: "VM provisioning failed",
		})
	// No VM is ordered while the cluster's vault-config Secret is missing: say so, rather
	// than that the VM is being provisioned.
	case order == nil && meta.IsStatusConditionFalse(waldurMachine.Status.Conditions, VaultConfigReadyCondition):
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "VaultConfigNotFound",
			Message: meta.FindStatusCondition(waldurMachine.Status.Conditions, VaultConfigReadyCondition).Message,
		})
	default:
		meta.SetStatusCondition(&waldurMachine.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "Provisioning",
			Message: "VM is being provisioned",
		})
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *WaldurMachineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta2.WaldurMachine{}).
		Named("waldurmachine").
		Complete(r)
}
