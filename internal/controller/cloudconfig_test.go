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
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

// osTemplate is a base template that uses more of cloud-init than the provider merges.
const osTemplate = `#cloud-config
package_update: true
package_upgrade: true
cloud_init_modules:
 - write_files
 - disk_setup
 - mounts
users:
  - name: root
    ssh_authorized_keys:
      - "ssh-ed25519 AAAAtest admin"
disk_setup:
  /dev/sdb:
    table_type: gpt
    layout: true
    overwrite: false
fs_setup:
  - label: longhorn_data
    filesystem: btrfs
    device: /dev/sdb1
mounts:
- [/dev/sdb1, /opt/rke2_storage, auto, "defaults", "0", "2"]
write_files:
  - path: /etc/profile.d/kube.sh
    append: true
    permissions: 0644
    content: |
      export KUBECONFIG=/etc/rancher/rke2/rke2.yaml
runcmd:
  - systemctl enable iscsid
`

func renderRancher(t *testing.T, static string) string {
	t.Helper()
	out, err := BuildRancherAgentUserData(RancherAgentInput{
		StaticCloudInit: []byte(static),
		VaultParams: RancherVaultParams{
			Addr: "https://vault.example.invalid", SecretPath: "kv/data/test/c1",
			RoleID: "role-id-value", SecretID: "secret-id-value",
		},
		RancherURL: "https://rancher.example.invalid",
		NodeType:   infrastructurev1beta2.WorkerNode,
	})
	if err != nil {
		t.Fatalf("BuildRancherAgentUserData: %v", err)
	}
	return out
}

func TestBaseTemplateKeepsEveryKey(t *testing.T) {
	out := renderRancher(t, osTemplate)

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("user_data is not valid YAML: %v\n%s", err, out)
	}
	for _, key := range []string{
		"package_update", "package_upgrade", "cloud_init_modules", "users",
		"disk_setup", "fs_setup", "mounts", "write_files", "runcmd",
	} {
		if _, ok := doc[key]; !ok {
			t.Errorf("user_data lost %q:\n%s", key, out)
		}
	}
	if !strings.Contains(out, "ssh-ed25519 AAAAtest admin") {
		t.Errorf("user_data lost the SSH key:\n%s", out)
	}
	if got := strings.Count(out, "#cloud-config"); got != 1 {
		t.Errorf("user_data has %d #cloud-config lines, want 1:\n%s", got, out)
	}
	if !strings.HasPrefix(out, "#cloud-config\n") {
		t.Errorf("user_data does not start with #cloud-config")
	}
	if strings.Contains(out, jinjaHeader) {
		t.Errorf("user_data is marked as a Jinja template though no input was:\n%s", out)
	}
}

func TestBaseTemplateKeepsWriteFilesEntriesVerbatim(t *testing.T) {
	out := renderRancher(t, osTemplate)

	var ci struct {
		WriteFiles []map[string]any `yaml:"write_files"`
	}
	if err := yaml.Unmarshal([]byte(out), &ci); err != nil {
		t.Fatal(err)
	}
	var kube map[string]any
	for _, f := range ci.WriteFiles {
		if f["path"] == "/etc/profile.d/kube.sh" {
			kube = f
		}
	}
	if kube == nil {
		t.Fatalf("the template's write_files entry is gone:\n%s", out)
	}
	if kube["append"] != true {
		t.Errorf("append: true was dropped: %v", kube)
	}
	// Re-encoding would turn the YAML 1.1 octal 0644 into another number.
	if !strings.Contains(out, "permissions: 0644") {
		t.Errorf("permissions: 0644 was not kept as written:\n%s", out)
	}
	if ci.WriteFiles[0]["path"] != vaultRoleIDPath {
		t.Errorf("the provider's files do not come first: %v", ci.WriteFiles[0]["path"])
	}
}

func TestBaseTemplateMayNotWriteProviderFiles(t *testing.T) {
	for _, path := range providerOwnedPaths {
		tmpl := "write_files:\n  - path: " + path + "\n    content: x\n"
		if _, err := ValidateBaseTemplate([]byte(tmpl)); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("ValidateBaseTemplate accepts a template writing %s: %v", path, err)
		}
		if _, err := BuildRancherAgentUserData(RancherAgentInput{StaticCloudInit: []byte(tmpl)}); err == nil {
			t.Errorf("BuildRancherAgentUserData accepts a template writing %s", path)
		}
	}
}

func TestValidateBaseTemplateRejectsMalformedTemplates(t *testing.T) {
	for name, tmpl := range map[string]string{
		"not a mapping":       "- a\n- b\n",
		"runcmd not a list":   "runcmd: echo hi\n",
		"write_files no path": "write_files:\n  - content: x\n",
		"invalid YAML":        "runcmd: [\n",
	} {
		if _, err := ValidateBaseTemplate([]byte(tmpl)); err == nil {
			t.Errorf("%s: ValidateBaseTemplate accepts %q", name, tmpl)
		}
	}
	if w, err := ValidateBaseTemplate([]byte(osTemplate)); err != nil || len(w) != 0 {
		t.Errorf("ValidateBaseTemplate(osTemplate) = %v, %v; want no warnings, no error", w, err)
	}
	if w, err := ValidateBaseTemplate(nil); err != nil || len(w) != 0 {
		t.Errorf("ValidateBaseTemplate(empty) = %v, %v", w, err)
	}
}

func TestValidateBaseTemplateWarnsAboutReboots(t *testing.T) {
	tmpl := `runcmd:
  - systemctl disable rebootmgr.service
  - touch /run/reboot-required
  - echo rebooting soon
  - reboot -h now
  - [systemctl, reboot]
  - sudo shutdown -r now
bootcmd:
  - init 6
`
	warnings, err := ValidateBaseTemplate([]byte(tmpl))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`runcmd step 3 ("reboot -h now")`,
		`runcmd step 4 ("systemctl reboot")`,
		`runcmd step 5 ("sudo shutdown -r now")`,
		`bootcmd step 0 ("init 6")`,
	}
	if len(warnings) != len(want) {
		t.Fatalf("warnings = %q, want %d", warnings, len(want))
	}
	for i := range want {
		if !strings.HasPrefix(warnings[i], want[i]) {
			t.Errorf("warning %d = %q, want prefix %q", i, warnings[i], want[i])
		}
	}
}

const rke2Bootstrap = `## template: jinja
#cloud-config
ntp:
  enabled: true
users:
  - name: capi
write_files:
  - path: /etc/rancher/rke2/config.yaml
    owner: root:root
    permissions: '0640'
    content: |
      server: https://10.0.0.1:9345
      token: join-token
runcmd:
  - systemctl enable --now rke2-server
`

func TestStripRKE2TokenKeepsOtherBootstrapKeys(t *testing.T) {
	sanitised, token, err := stripRKE2Token([]byte(rke2Bootstrap))
	if err != nil {
		t.Fatal(err)
	}
	if token != "join-token" {
		t.Errorf("token = %q", token)
	}
	out := string(sanitised)
	if strings.Contains(out, "join-token") {
		t.Errorf("the join token is still in the bootstrap data:\n%s", out)
	}
	for _, want := range []string{"ntp:", "name: capi", "server: https://10.0.0.1:9345", "permissions: '0640'"} {
		if !strings.Contains(out, want) {
			t.Errorf("sanitised bootstrap lost %q:\n%s", want, out)
		}
	}
}

func TestMergeCloudInitJoinsListsAndRejectsConflicts(t *testing.T) {
	sanitised, _, err := stripRKE2Token([]byte(rke2Bootstrap))
	if err != nil {
		t.Fatal(err)
	}
	in := MergeInput{
		BootstrapCloudInit: sanitised,
		StaticCloudInit:    []byte(osTemplate),
		VaultParams:        VaultParams{Addr: "https://vault.example.invalid", SecretPath: "kv/data/rke2", SecretID: "s"},
	}
	out, err := mergeCloudInit(in)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Users  []map[string]any `yaml:"users"`
		RunCmd []any            `yaml:"runcmd"`
		NTP    map[string]any   `yaml:"ntp"`
		Disk   map[string]any   `yaml:"disk_setup"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Users) != 2 || doc.Users[0]["name"] != "root" || doc.Users[1]["name"] != "capi" {
		t.Errorf("users not joined template-first: %v", doc.Users)
	}
	wantRun := []any{rke2FetchScriptPath, "systemctl enable iscsid", "systemctl enable --now rke2-server"}
	if len(doc.RunCmd) != len(wantRun) {
		t.Fatalf("runcmd = %v, want %v", doc.RunCmd, wantRun)
	}
	for i := range wantRun {
		if doc.RunCmd[i] != wantRun[i] {
			t.Errorf("runcmd[%d] = %v, want %v", i, doc.RunCmd[i], wantRun[i])
		}
	}
	if doc.NTP == nil || doc.Disk == nil {
		t.Errorf("merged user_data lost ntp or disk_setup:\n%s", out)
	}
	// CAPRKE2 bootstrap data is a Jinja template: the header must stay the first line.
	if !strings.HasPrefix(out, jinjaHeader+"\n#cloud-config\n") || strings.Count(out, jinjaHeader) != 1 {
		t.Errorf("user_data does not start with exactly one %q line:\n%s", jinjaHeader, out)
	}

	in.StaticCloudInit = []byte("ntp:\n  enabled: false\n")
	if _, err := mergeCloudInit(in); err == nil || !strings.Contains(err.Error(), `"ntp"`) {
		t.Errorf("a key set by both the template and the bootstrap data is not a conflict: %v", err)
	}
}
