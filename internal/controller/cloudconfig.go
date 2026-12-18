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
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	keyWriteFiles = "write_files"
	keyRunCmd     = "runcmd"
	keyBootCmd    = "bootcmd"

	cloudConfigHeader = "#cloud-config"
	// jinjaHeader asks cloud-init to render the document with Jinja first. It only
	// works as the very first line, so it is carried over from the inputs.
	jinjaHeader = "## template: jinja"

	vaultRoleIDPath        = "/etc/vault/role-id"
	vaultSecretIDPath      = "/etc/vault/secret-id"
	rancherAgentConfigPath = "/etc/rancher-agent/config.yaml"
	rke2FetchScriptPath    = "/var/opt/scripts/vault-fetch-rke2-token.sh"
)

// providerOwnedPaths are the files the provider writes into user_data, or its scripts
// create at boot. A base template that writes one of them would clash with the provider.
var providerOwnedPaths = []string{
	vaultRoleIDPath,
	vaultSecretIDPath,
	rancherFetchScriptPath,
	rancherInstallScriptPath,
	rancherAgentConfigPath,
	rke2FetchScriptPath,
}

// rebootCommand matches a command that reboots or halts the machine.
var rebootCommand = regexp.MustCompile(
	`(^|[;&|(]|\s)(sudo\s+)?(reboot|poweroff|halt|shutdown)(\s|;|$)` +
		`|systemctl\s+(reboot|poweroff|halt|kexec)\b` +
		`|\binit\s+[06]\b`)

// cloudConfig is a #cloud-config document held as YAML nodes, so that the keys the
// provider does not handle, comments and scalar spellings (0644, yes, ~) pass
// through unchanged instead of being dropped or re-encoded.
type cloudConfig struct {
	root  *yaml.Node // a mapping node
	jinja bool       // the document starts with "## template: jinja"
}

// parseCloudConfig parses a #cloud-config document. Empty input is an empty document.
func parseCloudConfig(data []byte, what string) (*cloudConfig, error) {
	c := &cloudConfig{root: &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}}
	if strings.TrimSpace(string(data)) == "" {
		return c, nil
	}
	first, _, _ := strings.Cut(strings.TrimLeft(string(data), " \t\r\n"), "\n")
	c.jinja = strings.TrimSpace(first) == jinjaHeader
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to parse %s cloud-init: %w", what, err)
	}
	if len(doc.Content) == 0 {
		return c, nil
	}
	switch n := doc.Content[0]; {
	case n.Kind == yaml.MappingNode:
		c.root = n
	case n.Kind == yaml.ScalarNode && n.Tag == "!!null":
	default:
		return nil, fmt.Errorf("%s cloud-init is not a YAML mapping", what)
	}
	// The output gets its own header lines; drop the input's so they are not repeated.
	c.root.HeadComment = withoutHeader(c.root.HeadComment)
	if len(c.root.Content) > 0 {
		c.root.Content[0].HeadComment = withoutHeader(c.root.Content[0].HeadComment)
	}
	return c, nil
}

func withoutHeader(comment string) string {
	var kept []string
	for line := range strings.SplitSeq(comment, "\n") {
		if t := strings.TrimSpace(line); t != cloudConfigHeader && t != jinjaHeader {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

// index returns the position of key's key node in the mapping, or -1.
func (c *cloudConfig) index(key string) int {
	for i := 0; i+1 < len(c.root.Content); i += 2 {
		if c.root.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// list returns the items of a list-valued key; a missing or null key has none.
func (c *cloudConfig) list(key string) ([]*yaml.Node, error) {
	i := c.index(key)
	if i < 0 {
		return nil, nil
	}
	switch v := c.root.Content[i+1]; {
	case v.Kind == yaml.SequenceNode:
		return v.Content, nil
	case isNull(v):
		return nil, nil
	}
	return nil, fmt.Errorf("%s must be a list", key)
}

// wrapList puts before ahead of key's items and after behind them.
func (c *cloudConfig) wrapList(key string, before, after []*yaml.Node) error {
	items, err := c.list(key)
	if err != nil {
		return err
	}
	all := make([]*yaml.Node, 0, len(before)+len(items)+len(after))
	all = append(append(append(all, before...), items...), after...)
	if len(all) == 0 {
		return nil
	}
	i := c.index(key)
	switch {
	case i >= 0 && c.root.Content[i+1].Kind == yaml.SequenceNode:
		c.root.Content[i+1].Content = all
	case i >= 0:
		c.root.Content[i+1] = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: all}
	default:
		c.root.Content = append(c.root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: all})
	}
	return nil
}

// absorb adds other's keys to c. A list in both is joined, c's items first; any
// other key set in both is a conflict, as neither value can be dropped silently.
func (c *cloudConfig) absorb(other *cloudConfig, mine, theirs string) error {
	c.jinja = c.jinja || other.jinja
	for i := 0; i+1 < len(other.root.Content); i += 2 {
		key, value := other.root.Content[i], other.root.Content[i+1]
		j := c.index(key.Value)
		if j < 0 {
			c.root.Content = append(c.root.Content, key, value)
			continue
		}
		current := c.root.Content[j+1]
		switch {
		case isNull(value):
		case isNull(current):
			c.root.Content[j+1] = value
		case current.Kind == yaml.SequenceNode && value.Kind == yaml.SequenceNode:
			current.Content = append(current.Content, value.Content...)
		default:
			return fmt.Errorf("both the %s and the %s cloud-init set %q", mine, theirs, key.Value)
		}
	}
	return nil
}

// render returns the document as user_data.
func (c *cloudConfig) render() (string, error) {
	out, err := yaml.Marshal(c.root)
	if err != nil {
		return "", err
	}
	header := cloudConfigHeader + "\n"
	if c.jinja {
		header = jinjaHeader + "\n" + header
	}
	return header + string(out), nil
}

// encodeNodes turns provider-built values into YAML nodes.
func encodeNodes(values ...any) ([]*yaml.Node, error) {
	nodes := make([]*yaml.Node, 0, len(values))
	for _, v := range values {
		n := &yaml.Node{}
		if err := n.Encode(v); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// mappingValue returns the value node of key in a mapping node, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// checkOwnedPaths fails when a write_files entry of c writes a provider-owned path.
func checkOwnedPaths(c *cloudConfig, what string) error {
	files, err := c.list(keyWriteFiles)
	if err != nil {
		return fmt.Errorf("%s cloud-init: %w", what, err)
	}
	for i, f := range files {
		path := mappingValue(f, "path")
		if path == nil {
			return fmt.Errorf("%s cloud-init: write_files entry %d has no path", what, i)
		}
		for _, owned := range providerOwnedPaths {
			if path.Value == owned {
				return fmt.Errorf("%s cloud-init writes %s, which the provider owns", what, owned)
			}
		}
	}
	return nil
}

// commandText returns a runcmd or bootcmd step as one line: a string as it is, a
// list (argv form) joined with spaces.
func commandText(step *yaml.Node) string {
	if step.Kind != yaml.SequenceNode {
		return step.Value
	}
	parts := make([]string, 0, len(step.Content))
	for _, p := range step.Content {
		parts = append(parts, p.Value)
	}
	return strings.Join(parts, " ")
}

// ValidateBaseTemplate checks the base cloud-init template from BASE_TEMPLATE_CONFIGMAP.
// An error means the provider cannot use it: it is not a cloud-config mapping, a key
// the provider merges is not a list, or it writes a file the provider owns. Warnings
// name steps that reboot the VM, which would cut off the steps after them.
func ValidateBaseTemplate(data []byte) (warnings []string, err error) {
	c, err := parseCloudConfig(data, "base template")
	if err != nil {
		return nil, err
	}
	if err := checkOwnedPaths(c, "base template"); err != nil {
		return nil, err
	}
	for _, key := range []string{keyRunCmd, keyBootCmd} {
		steps, err := c.list(key)
		if err != nil {
			return nil, fmt.Errorf("base template cloud-init: %w", err)
		}
		for i, step := range steps {
			text := commandText(step)
			if !rebootCommand.MatchString(text) {
				continue
			}
			if key == keyBootCmd {
				warnings = append(warnings, fmt.Sprintf(
					"bootcmd step %d (%q) reboots the VM: bootcmd runs on every boot, so this loops unless guarded",
					i, text))
			} else {
				warnings = append(warnings, fmt.Sprintf(
					"runcmd step %d (%q) reboots the VM: the steps after it, including the provider's, "+
						"would not run; use power_state instead", i, text))
			}
		}
	}
	return warnings, nil
}
