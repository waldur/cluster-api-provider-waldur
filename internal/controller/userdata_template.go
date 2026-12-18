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
	"bytes"
	"context"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

const (
	// The template delimiters. Jinja2 and Helm leave them alone, so a template rendered
	// beforehand by another tool keeps them, and shell syntax such as [[ … ]] or a literal
	// {{ in the cloud-init does not clash with them.
	userDataTemplateLeftDelim  = "<%"
	userDataTemplateRightDelim = "%>"

	// maxUserDataBase64 is OpenStack Nova's limit on user data, after base64 encoding.
	maxUserDataBase64 = 65535
	// maxUserDataBytes is the largest user data that stays within maxUserDataBase64 once
	// encoded: 49,149 bytes encode to 65,532.
	maxUserDataBytes = maxUserDataBase64 / 4 * 3

	// UserDataTemplateReadyCondition reports whether the user data template of a
	// WaldurMachine with spec.userDataTemplateRef could be rendered.
	UserDataTemplateReadyCondition = "UserDataTemplateReady"

	userDataTemplateRenderedReason      = "Rendered"
	userDataTemplateNotFoundReason      = "TemplateNotFound"
	userDataTemplateInvalidReason       = "TemplateInvalid"
	userDataTooLargeReason              = "UserDataTooLarge"
	userDataVaultNotConfiguredReason    = "VaultNotConfigured"
	userDataVaultConfigIncompleteReason = "VaultConfigIncomplete"
)

// secretIDPlaceholder stands in for the SecretID while the template is checked, before a
// real one is minted. It has the length of a Vault SecretID (a UUID), so the size checked
// with it is the size of the final user data.
const secretIDPlaceholder = "SECRETID-PLACEHOLDER-0000-0000000000"

// roleIDPlaceholder stands in for an empty RoleID while the template is checked, to find
// out whether the template uses it.
const roleIDPlaceholder = "ROLEID-PLACEHOLDER-00000000000000000"

// UserDataTemplateData is what a user data template can read.
type UserDataTemplateData struct {
	// VaultRoleID is role_id from vault-config-<namespace>.<cluster>.
	VaultRoleID string
	// VaultSecretID is the single-use SecretID minted for this VM.
	VaultSecretID string
	// MachineName is the WaldurMachine's name, which is also the VM's name.
	MachineName string
	// ClusterName is the CAPI cluster's name.
	ClusterName string
	// Namespace is the WaldurMachine's namespace.
	Namespace string
	// NodeType is spec.nodeType: controlplane, worker or storage.
	NodeType string
}

// errUserDataTemplate marks a template that cannot be used as it is. The reconcile retries,
// but nothing changes until the template or the machine's spec does.
var errUserDataTemplate = errors.New("user data template cannot be used")

// userDataTemplateError is an error with the reason it is reported under.
type userDataTemplateError struct {
	reason string
	msg    string
}

func (e *userDataTemplateError) Error() string { return e.msg }

func (e *userDataTemplateError) Unwrap() error { return errUserDataTemplate }

func templateErrorf(reason, format string, args ...any) error {
	return &userDataTemplateError{reason: reason, msg: fmt.Sprintf(format, args...)}
}

// parseUserDataTemplate parses a user data template. It adds no functions to Go's
// built-in ones, so a template can read only the data it is given, and it refuses loops and
// sub-templates (see checkTemplateNodes).
func parseUserDataTemplate(name, text string) (*template.Template, error) {
	tmpl, err := template.New(name).
		Delims(userDataTemplateLeftDelim, userDataTemplateRightDelim).
		Option("missingkey=error").
		Parse(text)
	if err != nil {
		return nil, templateErrorf(userDataTemplateInvalidReason, "user data template %s does not parse: %v", name, err)
	}
	if len(tmpl.Templates()) > 1 {
		return nil, templateErrorf(userDataTemplateInvalidReason,
			"user data template %s defines sub-templates (define or block), which are not allowed", name)
	}
	if tmpl.Tree != nil {
		if err := checkTemplateNodes(tmpl.Tree, name, tmpl.Root); err != nil {
			return nil, err
		}
	}
	return tmpl, nil
}

// checkTemplateNodes refuses range and template actions. The size limit bounds what a
// template writes, but not the work it does: a range that writes nothing runs as long as it
// likes and cannot be stopped, blocking every WaldurMachine reconcile, and recursion through
// template grows the stack past the controller's memory limit before Go's depth limit ends
// it. Without them a template does work in proportion to its length.
func checkTemplateNodes(tree *parse.Tree, name string, node parse.Node) error {
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, child := range n.Nodes {
			if err := checkTemplateNodes(tree, name, child); err != nil {
				return err
			}
		}
	case *parse.IfNode:
		return checkBranches(tree, name, n.List, n.ElseList)
	case *parse.WithNode:
		return checkBranches(tree, name, n.List, n.ElseList)
	case *parse.RangeNode:
		return templateErrorf(userDataTemplateInvalidReason,
			"user data template %s uses range (line %d), which is not allowed", name, lineOf(tree, n))
	case *parse.TemplateNode:
		return templateErrorf(userDataTemplateInvalidReason,
			"user data template %s uses template or block (line %d), which is not allowed", name, lineOf(tree, n))
	}
	return nil
}

func checkBranches(tree *parse.Tree, name string, branches ...*parse.ListNode) error {
	for _, b := range branches {
		if err := checkTemplateNodes(tree, name, b); err != nil {
			return err
		}
	}
	return nil
}

// lineOf returns the line a node starts on.
func lineOf(tree *parse.Tree, n parse.Node) int {
	location, _ := tree.ErrorContext(n)
	var line int
	// The location is "name:line:col".
	if parts := strings.Split(location, ":"); len(parts) >= 3 {
		_, _ = fmt.Sscanf(parts[len(parts)-2], "%d", &line)
	}
	return line
}

// errUserDataTooLarge stops a render whose output no longer fits in a VM's user data.
var errUserDataTooLarge = errors.New("user data too large")

// limitedBuffer is a buffer that refuses to grow past limit bytes. A template can loop
// (range over an integer), so without the limit one line could produce gigabytes and get
// the controller killed for running out of memory, before any size check ran.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errUserDataTooLarge
	}
	return b.Buffer.Write(p)
}

// renderUserData executes the template, stopping as soon as the output no longer fits in a
// VM's user data.
func renderUserData(tmpl *template.Template, data UserDataTemplateData) (string, error) {
	buf := &limitedBuffer{limit: maxUserDataBytes}
	if err := tmpl.Execute(buf, data); err != nil {
		if errors.Is(err, errUserDataTooLarge) {
			return "", templateErrorf(userDataTooLargeReason,
				"user data rendered from %s is larger than %d bytes, the most OpenStack accepts (%d base64-encoded)",
				tmpl.Name(), maxUserDataBytes, maxUserDataBase64)
		}
		return "", templateErrorf(userDataTemplateInvalidReason, "user data template %s cannot be rendered: %v", tmpl.Name(), err)
	}
	return buf.String(), nil
}

// checkUserDataTemplate renders the template with a placeholder SecretID, and fails unless
// the result uses the SecretID and fits in a VM's user data. An empty RoleID is replaced by
// a placeholder too, and fails the check if the template uses it. It runs before a SecretID
// is minted, so a template that cannot be used leaves no SecretID behind.
func checkUserDataTemplate(tmpl *template.Template, data UserDataTemplateData) error {
	data.VaultSecretID = secretIDPlaceholder
	noRoleID := data.VaultRoleID == ""
	if noRoleID {
		data.VaultRoleID = roleIDPlaceholder
	}
	out, err := renderUserData(tmpl, data)
	if err != nil {
		return err
	}
	if !strings.Contains(out, secretIDPlaceholder) {
		return templateErrorf(userDataTemplateInvalidReason,
			"user data template %s does not use .VaultSecretID, so the VM could not log in to Vault", tmpl.Name())
	}
	if noRoleID && strings.Contains(out, roleIDPlaceholder) {
		return templateErrorf(userDataVaultConfigIncompleteReason,
			"user data template %s uses .VaultRoleID, but %s has no role_id",
			tmpl.Name(), vaultConfigSecretName(data.Namespace, data.ClusterName))
	}
	return nil
}

// readUserDataTemplate reads the referenced ConfigMap entry, without the manager's cache:
// a cached read would make the manager watch every ConfigMap in the cluster.
func (r *WaldurMachineReconciler) readUserDataTemplate(
	ctx context.Context, namespace string, ref infrastructurev1beta2.UserDataTemplateRef,
) (*template.Template, error) {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: namespace, Name: ref.Name}
	if err := getLatest(ctx, r.APIReader, r.Client, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, templateErrorf(userDataTemplateNotFoundReason, "ConfigMap %s/%s not found", namespace, ref.Name)
		}
		return nil, errors.Wrapf(err, "unable to read ConfigMap %s/%s", namespace, ref.Name)
	}
	text, ok := cm.Data[ref.Key]
	if !ok {
		return nil, templateErrorf(userDataTemplateNotFoundReason, "ConfigMap %s/%s has no key %q", namespace, ref.Name, ref.Key)
	}
	return parseUserDataTemplate(fmt.Sprintf("%s/%s[%s]", namespace, ref.Name, ref.Key), text)
}

// buildUserDataFromTemplate renders the VM's user data from spec.userDataTemplateRef. The
// template is read and checked first; only then is a SecretID minted and the template
// rendered with it.
//
// Returns (userData, secretID, roleName, err). As on the other Vault paths, the caller
// revokes the SecretID if the VM order fails.
func (r *WaldurMachineReconciler) buildUserDataFromTemplate(
	ctx context.Context, machine *capiMachine, waldurMachine *infrastructurev1beta2.WaldurMachine,
) (userData, secretID, roleName string, err error) {
	defer func() { setUserDataTemplateCondition(waldurMachine, err) }()

	ref := *waldurMachine.Spec.UserDataTemplateRef
	if r.VaultClient == nil {
		return "", "", "", templateErrorf(userDataVaultNotConfiguredReason,
			"spec.userDataTemplateRef needs Vault, which the controller is not configured with")
	}
	vaultConfigSecret, err := r.readVaultConfigSecret(ctx, waldurMachine, machine.ClusterName)
	if err != nil {
		return "", "", "", err
	}
	roleName = string(vaultConfigSecret.Data["role_name"])
	if roleName == "" {
		return "", "", "", templateErrorf(userDataVaultConfigIncompleteReason, "%s has no role_name",
			vaultConfigSecretName(waldurMachine.Namespace, machine.ClusterName))
	}

	tmpl, err := r.readUserDataTemplate(ctx, waldurMachine.Namespace, ref)
	if err != nil {
		return "", "", "", err
	}
	data := UserDataTemplateData{
		VaultRoleID: string(vaultConfigSecret.Data["role_id"]),
		MachineName: waldurMachine.Name,
		ClusterName: machine.ClusterName,
		Namespace:   waldurMachine.Namespace,
		NodeType:    string(waldurMachine.Spec.NodeType),
	}
	if err := checkUserDataTemplate(tmpl, data); err != nil {
		return "", "", "", err
	}

	logf.FromContext(ctx).Info("Rendering user data from the template",
		"machine", waldurMachine.Name, "configMap", ref.Name, "key", ref.Key, "roleName", roleName)
	data.VaultSecretID, err = r.VaultClient.GenerateSecretID(ctx, roleName)
	if err != nil {
		return "", "", "", errors.Wrap(err, "failed to generate Vault secret_id")
	}
	userData, err = renderUserData(tmpl, data)
	if err != nil {
		// Possible only if the SecretID is longer than the placeholder.
		r.revokeSecretID(ctx, roleName, data.VaultSecretID)
		return "", "", "", err
	}
	return userData, data.VaultSecretID, roleName, nil
}

// setUserDataTemplateCondition records the outcome of rendering the user data template:
// true once rendered, false with the reason when the template cannot be used. Other errors,
// such as an unreachable Vault, leave the condition as it is.
func setUserDataTemplateCondition(waldurMachine *infrastructurev1beta2.WaldurMachine, err error) {
	cond := metav1.Condition{
		Type:    UserDataTemplateReadyCondition,
		Status:  metav1.ConditionTrue,
		Reason:  userDataTemplateRenderedReason,
		Message: "User data rendered from the template",
	}
	if err != nil {
		var tErr *userDataTemplateError
		if !errors.As(err, &tErr) {
			return
		}
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, tErr.reason, tErr.msg
	}
	meta.SetStatusCondition(&waldurMachine.Status.Conditions, cond)
}
