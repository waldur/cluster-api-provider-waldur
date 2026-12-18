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
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/pkg/errors"
	waldurclient "github.com/waldur/go-client"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

// A template as another tool would leave it: shell [[ … ]], a literal {{ … }} meant for
// something else, and the provider's values inside <% %>.
const testUserDataTemplate = `#cloud-config
write_files:
- path: /etc/vault/role-id
  content: <% .VaultRoleID %>
- path: /etc/vault/secret-id
  content: <% .VaultSecretID %>
- path: /var/opt/scripts/install.sh
  content: |
    [[ -f /etc/done ]] && exit 0
    kubectl get nodes -o go-template='{{ range .items }}{{ .metadata.name }}{{ end }}'
    echo <% .MachineName %> <% .ClusterName %> <% .Namespace %>
    install --<% if eq .NodeType "controlplane" %>etcd --controlplane<% else %>worker<% end %>
`

func TestRenderUserDataTemplate(t *testing.T) {
	tmpl, err := parseUserDataTemplate("t", testUserDataTemplate)
	if err != nil {
		t.Fatal(err)
	}
	data := UserDataTemplateData{
		VaultRoleID: "role-1", VaultSecretID: "secret-1",
		MachineName: "m1", ClusterName: "c1", Namespace: "ns", NodeType: "controlplane",
	}
	out, err := renderUserData(tmpl, data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"content: role-1\n",
		"content: secret-1\n",
		"[[ -f /etc/done ]] && exit 0\n",
		"-o go-template='{{ range .items }}{{ .metadata.name }}{{ end }}'\n",
		"echo m1 c1 ns\n",
		"install --etcd --controlplane\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("user data lacks %q:\n%s", want, out)
		}
	}

	data.NodeType = "worker"
	out, err = renderUserData(tmpl, data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "install --worker\n") {
		t.Errorf("worker user data lacks the worker role:\n%s", out)
	}
}

func TestUnusableUserDataTemplates(t *testing.T) {
	cases := map[string]struct {
		text   string
		reason string
	}{
		"does not parse":        {"x: <% .VaultSecretID", userDataTemplateInvalidReason},
		"unknown function":      {`x: <% env "HOME" %><% .VaultSecretID %>`, userDataTemplateInvalidReason},
		"unknown field":         {"x: <% .VaultSecretID %> <% .Password %>", userDataTemplateInvalidReason},
		"no SecretID":           {"x: <% .VaultRoleID %>", userDataTemplateInvalidReason},
		"too large":             {"x: <% .VaultSecretID %>\n" + strings.Repeat("a", 49200), userDataTooLargeReason},
		"SecretID in a comment": {"x: <%/* .VaultSecretID */%>", userDataTemplateInvalidReason},
		// fmt pads to at most 10^6 characters per action: stopped at the limit, not after.
		"padded printf":         {`x: <% .VaultSecretID %><% printf "%0999999d" 1 %>`, userDataTooLargeReason},
		"RoleID used but empty": {"x: <% .VaultSecretID %> <% .VaultRoleID %>", userDataVaultConfigIncompleteReason},
		// Loops and sub-templates do unbounded work without writing anything.
		"range":           {"x: <% .VaultSecretID %>\n<% range 100000 %><% range 100000 %><% end %><% end %>", userDataTemplateInvalidReason},
		"range in an if":  {"x: <% .VaultSecretID %><% if true %><% else %><% range 3 %><% end %><% end %>", userDataTemplateInvalidReason},
		"range in a with": {"x: <% with .VaultSecretID %><% . %><% range 3 %><% end %><% end %>", userDataTemplateInvalidReason},
		"recursion":       {`x: <% .VaultSecretID %><% define "a" %><% template "a" %><% end %><% template "a" %>`, userDataTemplateInvalidReason},
		"block":           {`x: <% .VaultSecretID %><% block "b" . %>y<% end %>`, userDataTemplateInvalidReason},
		"define, unused":  {`x: <% .VaultSecretID %><% define "a" %>y<% end %>`, userDataTemplateInvalidReason},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tmpl, err := parseUserDataTemplate("t", tc.text)
			if err == nil {
				err = checkUserDataTemplate(tmpl, UserDataTemplateData{})
			}
			var tErr *userDataTemplateError
			if !errors.As(err, &tErr) {
				t.Fatalf("got %v, want a template error", err)
			}
			if tErr.reason != tc.reason {
				t.Fatalf("reason %q, want %q (%v)", tErr.reason, tc.reason, err)
			}
		})
	}
}

func TestUserDataSizeLimitIsExact(t *testing.T) {
	// The largest user data OpenStack accepts: 49,152 bytes encode to 65,536 base64 bytes,
	// one too many, so 49,149 (65,532 encoded) is the largest multiple of 3 that fits.
	prefix := "x: <% .VaultSecretID %>\n"
	fixed := len("x: ") + len(secretIDPlaceholder) + 1
	for size, fits := range map[int]bool{49149: true, 49152: false} {
		tmpl, err := parseUserDataTemplate("t", prefix+strings.Repeat("a", size-fixed))
		if err != nil {
			t.Fatal(err)
		}
		err = checkUserDataTemplate(tmpl, UserDataTemplateData{})
		if fits != (err == nil) {
			t.Errorf("%d bytes: got %v, want fits=%v", size, err, fits)
		}
	}
}

// templateTestReconciler returns a reconciler whose Kubernetes objects are the given ones,
// with Waldur knowing the project, no VM, and no offering: an order cannot be built, so
// createVM stops after the user data, and the fake fails the test if anything is ordered.
func templateTestReconciler(t *testing.T, vault *recordingVault, objs ...client.Object) *WaldurMachineReconciler {
	t.Helper()
	_, waldur := newFakeWaldur(t, map[string]string{"/api/projects/": testProjectJSON})
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &WaldurMachineReconciler{
		Client:            fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		Waldur:            waldur,
		OperatorNamespace: "operator",
	}
	if vault != nil {
		r.VaultClient = vault
	}
	return r
}

func templateConfigMap(key, text string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "node-user-data", Namespace: "ns"},
		Data:       map[string]string{key: text},
	}
}

// templateMachine returns a control-plane machine whose template is the "server" entry.
func templateMachine() (*infrastructurev1beta2.WaldurMachine, *infrastructurev1beta2.WaldurCluster, *capiMachine) {
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)
	wm.Spec.NodeType = infrastructurev1beta2.ControlPlaneNode
	wm.Spec.UserDataTemplateRef = &infrastructurev1beta2.UserDataTemplateRef{Name: "node-user-data", Key: "server"}
	return wm, wc, machine
}

func TestBuildUserDataFromTemplateWinsOverRancherFields(t *testing.T) {
	// The vault-config Secret selects the Rancher-agent path, yet the template is used.
	vault := &recordingVault{}
	r := templateTestReconciler(t, vault, rancherVaultConfig(), templateConfigMap("server", testUserDataTemplate))
	wm, _, machine := templateMachine()

	var logged strings.Builder
	ctx := logf.IntoContext(context.Background(), funcr.New(func(prefix, args string) {
		logged.WriteString(prefix + " " + args + "\n")
	}, funcr.Options{Verbosity: 10}))

	userData, secretID, roleName, err := r.buildUserDataFromTemplate(ctx, machine, wm)
	if err != nil {
		t.Fatal(err)
	}
	if len(vault.generated) != 1 || secretID != vault.generated[0] || roleName != "c1-role" {
		t.Fatalf("secretID %q, role %q; minted %v", secretID, roleName, vault.generated)
	}
	if !strings.Contains(userData, "content: "+secretID+"\n") || !strings.Contains(userData, "content: role-id\n") {
		t.Fatalf("user data does not carry the Vault credentials:\n%s", userData)
	}
	if strings.Contains(userData, rancherFetchScriptPath) || strings.Contains(userData, "rancher.example.invalid") {
		t.Fatalf("user data comes from the Rancher-agent path:\n%s", userData)
	}
	if strings.Contains(logged.String(), secretID) {
		t.Fatalf("a log line contains the SecretID:\n%s", logged.String())
	}
	cond := meta.FindStatusCondition(wm.Status.Conditions, UserDataTemplateReadyCondition)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v, want %s true", cond, UserDataTemplateReadyCondition)
	}
}

func TestCreateVMWithTemplateNeedsNoBootstrapData(t *testing.T) {
	// No Rancher fields and no bootstrap data Secret: the RKE2 path would wait, the template
	// path goes on to the order, which fails here, and so revokes the SecretID it minted.
	vault := &recordingVault{}
	vaultConfig := rancherVaultConfig()
	delete(vaultConfig.Data, "rancher_url")
	r := templateTestReconciler(t, vault, vaultConfig, templateConfigMap("server", testUserDataTemplate))
	wm, wc, machine := templateMachine()

	err := r.createVM(context.Background(), machine, wm, wc)
	if err == nil || errors.Is(err, errBootstrapNotReady) {
		t.Fatalf("got %v, want the order to fail after the user data was built", err)
	}
	if len(vault.generated) != 1 || len(vault.revoked) != 1 || vault.revoked[0] != vault.generated[0] {
		t.Fatalf("minted %v, revoked %v; want one SecretID, revoked", vault.generated, vault.revoked)
	}
}

func TestCreateVMMintsNoSecretIDForAnUnusableTemplate(t *testing.T) {
	cases := map[string]struct {
		objs   []client.Object
		vault  bool
		reason string
	}{
		"no Vault": {
			objs: []client.Object{templateConfigMap("server", testUserDataTemplate)}, reason: userDataVaultNotConfiguredReason,
		},
		"no ConfigMap": {
			objs: []client.Object{rancherVaultConfig()}, vault: true, reason: userDataTemplateNotFoundReason,
		},
		"no key": {
			objs:  []client.Object{rancherVaultConfig(), templateConfigMap("agent", testUserDataTemplate)},
			vault: true, reason: userDataTemplateNotFoundReason,
		},
		"no role_name": {
			objs:  []client.Object{vaultConfigWithout("role_name"), templateConfigMap("server", testUserDataTemplate)},
			vault: true, reason: userDataVaultConfigIncompleteReason,
		},
		"no role_id, used": {
			objs:  []client.Object{vaultConfigWithout("role_id"), templateConfigMap("server", testUserDataTemplate)},
			vault: true, reason: userDataVaultConfigIncompleteReason,
		},
		"no SecretID": {
			objs:  []client.Object{rancherVaultConfig(), templateConfigMap("server", "#cloud-config\n")},
			vault: true, reason: userDataTemplateInvalidReason,
		},
		"too large": {
			objs: []client.Object{rancherVaultConfig(),
				templateConfigMap("server", "x: <% .VaultSecretID %>\n"+strings.Repeat("a", 50000))},
			vault: true, reason: userDataTooLargeReason,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			vault := &recordingVault{}
			var v *recordingVault
			if tc.vault {
				v = vault
			}
			r := templateTestReconciler(t, v, tc.objs...)
			wm, wc, machine := templateMachine()

			err := r.createVM(context.Background(), machine, wm, wc)
			if !errors.Is(err, errUserDataTemplate) {
				t.Fatalf("got %v, want errUserDataTemplate", err)
			}
			if len(vault.generated) != 0 {
				t.Fatalf("minted %d SecretIDs for a template that cannot be used", len(vault.generated))
			}
			cond := meta.FindStatusCondition(wm.Status.Conditions, UserDataTemplateReadyCondition)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason {
				t.Fatalf("condition %+v, want false with reason %s", cond, tc.reason)
			}
		})
	}
}

func vaultConfigWithout(key string) *corev1.Secret {
	s := rancherVaultConfig()
	delete(s.Data, key)
	return s
}

func TestTemplateWithoutRoleIDNeedsNone(t *testing.T) {
	// A template that bakes the RoleID in works without role_id in vault-config.
	vault := &recordingVault{}
	r := templateTestReconciler(t, vault, vaultConfigWithout("role_id"),
		templateConfigMap("server", "secret: <% .VaultSecretID %>\nrole: baked-in\n"))
	wm, _, machine := templateMachine()

	userData, secretID, _, err := r.buildUserDataFromTemplate(context.Background(), machine, wm)
	if err != nil {
		t.Fatal(err)
	}
	if userData != "secret: "+secretID+"\nrole: baked-in\n" {
		t.Fatalf("user data %q", userData)
	}
}

func TestRejectedConstructsNameTheLine(t *testing.T) {
	_, err := parseUserDataTemplate("t", "a: <% .VaultSecretID %>\nb: 1\n<% range 3 %>x<% end %>\n")
	if err == nil || !strings.Contains(err.Error(), "uses range (line 3)") {
		t.Fatalf("got %v, want the range on line 3 named", err)
	}
}
