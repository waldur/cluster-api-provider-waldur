package controller

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

func buildRancherCloudInit(t *testing.T, nodeType infrastructurev1beta2.NodeType, static string) CloudInit {
	t.Helper()
	out, err := BuildRancherAgentUserData(RancherAgentInput{
		StaticCloudInit: []byte(static),
		VaultParams: RancherVaultParams{
			Addr:       "https://vault.example.invalid",
			SecretPath: "kv/data/test/c1",
			RoleID:     "role-id-value",
			SecretID:   "secret-id-value",
		},
		RancherURL: "https://rancher.example.invalid",
		NodeType:   nodeType,
	})
	if err != nil {
		t.Fatalf("BuildRancherAgentUserData: %v", err)
	}
	if !strings.HasPrefix(out, "#cloud-config\n") {
		t.Fatalf("user_data does not start with #cloud-config")
	}
	var ci CloudInit
	if err := yaml.Unmarshal([]byte(out), &ci); err != nil {
		t.Fatalf("user_data is not valid YAML: %v", err)
	}
	return ci
}

func fileContent(t *testing.T, ci CloudInit, path string) string {
	t.Helper()
	for _, f := range ci.WriteFiles {
		if f.Path == path {
			return f.Content
		}
	}
	t.Fatalf("user_data does not write %s", path)
	return ""
}

func TestRancherUserDataInstallsAgentAfterFetch(t *testing.T) {
	ci := buildRancherCloudInit(t, infrastructurev1beta2.ControlPlaneNode,
		"runcmd:\n- modprobe br_netfilter\n")

	want := []any{
		"modprobe br_netfilter",
		rancherFetchScriptPath + " && " + rancherInstallScriptPath,
	}
	if len(ci.RunCmd) != len(want) {
		t.Fatalf("runcmd = %v, want %v", ci.RunCmd, want)
	}
	for i := range want {
		if ci.RunCmd[i] != want[i] {
			t.Fatalf("runcmd[%d] = %v, want %v", i, ci.RunCmd[i], want[i])
		}
	}
	for _, cmd := range ci.RunCmd {
		if s, _ := cmd.(string); strings.Contains(s, "systemctl enable") {
			t.Fatalf("runcmd enables rancher-system-agent before it is installed: %q", s)
		}
	}
}

func TestRancherUserDataRolesFollowNodeType(t *testing.T) {
	cases := map[infrastructurev1beta2.NodeType]string{
		infrastructurev1beta2.ControlPlaneNode: "--etcd --controlplane",
		infrastructurev1beta2.WorkerNode:       "--worker",
		infrastructurev1beta2.StorageNode:      "--worker",
	}
	for nodeType, roles := range cases {
		t.Run(string(nodeType), func(t *testing.T) {
			script := fileContent(t, buildRancherCloudInit(t, nodeType, ""), rancherInstallScriptPath)
			if !strings.Contains(script, `--token "${TOKEN}" `+roles+"\n") {
				t.Fatalf("install script does not register with %q:\n%s", roles, script)
			}
			if nodeType != infrastructurev1beta2.ControlPlaneNode && strings.Contains(script, "--etcd") {
				t.Fatalf("%s node registers with etcd:\n%s", nodeType, script)
			}
		})
	}
}

func TestRancherUserDataCarriesCredentialsNotToken(t *testing.T) {
	ci := buildRancherCloudInit(t, infrastructurev1beta2.WorkerNode, "")
	if got := fileContent(t, ci, "/etc/vault/secret-id"); got != "secret-id-value\n" {
		t.Fatalf("secret-id file = %q", got)
	}
	fetch := fileContent(t, ci, rancherFetchScriptPath)
	for _, want := range []string{
		`VAULT_ADDR="https://vault.example.invalid"`,
		`VAULT_SECRET_PATH="kv/data/test/c1"`,
		`RANCHER_URL="https://rancher.example.invalid"`,
		"HTTP ${code}",
	} {
		if !strings.Contains(fetch, want) {
			t.Fatalf("fetch script lacks %q:\n%s", want, fetch)
		}
	}
}

// The scripts are POSIX sh run by cloud-init: check they at least parse.
func TestRancherUserDataScriptsParse(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	ci := buildRancherCloudInit(t, infrastructurev1beta2.ControlPlaneNode, "")
	for _, path := range []string{rancherFetchScriptPath, rancherInstallScriptPath} {
		file := filepath.Join(t.TempDir(), filepath.Base(path))
		if err := os.WriteFile(file, []byte(fileContent(t, ci, path)), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sh, "-n", file).CombinedOutput(); err != nil {
			t.Fatalf("%s does not parse: %v\n%s", path, err, out)
		}
	}
}

// runFetchScript runs the generated fetch script against vault, with /etc moved under a temp dir.
func runFetchScript(t *testing.T, vault http.Handler) (root, output string, err error) {
	t.Helper()
	for _, bin := range []string{"sh", "curl"} {
		if _, lookErr := exec.LookPath(bin); lookErr != nil {
			t.Skipf("no %s on PATH", bin)
		}
	}
	srv := httptest.NewServer(vault)
	t.Cleanup(srv.Close)

	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc/vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"role-id": "rid\n", "secret-id": "sid\n"} {
		if err := os.WriteFile(filepath.Join(root, "etc/vault", name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ci := buildRancherCloudInit(t, infrastructurev1beta2.WorkerNode, "")
	script := fileContent(t, ci, rancherFetchScriptPath)
	script = strings.ReplaceAll(script, "/etc/", root+"/etc/")
	script = strings.Replace(script, `VAULT_ADDR="https://vault.example.invalid"`, `VAULT_ADDR="`+srv.URL+`"`, 1)
	file := filepath.Join(root, "fetch.sh")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", file).CombinedOutput()
	return root, string(out), err
}

func TestRancherFetchScriptWritesAgentConfig(t *testing.T) {
	// Spaced JSON on purpose: the script must not depend on Vault's compact encoding.
	vault := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/approle/login":
			_, _ = w.Write([]byte(`{"auth": {"client_token": "hvs.test"}}`))
		case r.URL.Path == "/v1/kv/data/test/c1" && r.Header.Get("X-Vault-Token") == "hvs.test":
			_, _ = w.Write([]byte(`{"data": {"data": {"clusterToken": "reg-token"}}}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	root, out, err := runFetchScript(t, vault)
	if err != nil {
		t.Fatalf("fetch script failed: %v\n%s", err, out)
	}
	cfg, err := os.ReadFile(filepath.Join(root, "etc/rancher-agent/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "token: reg-token\nurl: https://rancher.example.invalid\n"; string(cfg) != want {
		t.Fatalf("config.yaml = %q, want %q", cfg, want)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/vault/secret-id")); !os.IsNotExist(err) {
		t.Fatalf("secret-id was not removed after use")
	}
}

func TestRancherFetchScriptReportsVaultErrors(t *testing.T) {
	// What an IP allowlist in front of Vault answers: plain text, not Vault's JSON.
	vault := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Forbidden"))
	})
	root, out, err := runFetchScript(t, vault)
	if err == nil {
		t.Fatalf("fetch script succeeded against a 403:\n%s", out)
	}
	if !strings.Contains(out, "Vault AppRole login: HTTP 403") || !strings.Contains(out, "Forbidden") {
		t.Fatalf("output does not name the status and body:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/rancher-agent/config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("config.yaml written despite the failed login")
	}
}
