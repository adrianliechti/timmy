package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"go.yaml.in/yaml/v4"
)

type kubeEntry = map[string]any

type kubeConfig struct {
	Version  string               `yaml:"apiVersion"`
	Kind     string               `yaml:"kind"`
	Clusters []kubeEntry          `yaml:"clusters,omitempty"`
	Users    []kubeEntry          `yaml:"users,omitempty"`
	Contexts []kubeEntry          `yaml:"contexts,omitempty"`
	Current  string               `yaml:"current-context,omitempty"`
	Other    map[string]yaml.Node `yaml:",inline"`
}

func kubeconfigPaths(explicit string) ([]string, error) {
	paths := []string{explicit}
	if explicit == "" {
		paths = slices.DeleteFunc(filepath.SplitList(os.Getenv("KUBECONFIG")), func(s string) bool { return s == "" })
	}
	if len(paths) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		paths = []string{filepath.Join(home, ".kube", "config")}
	}
	unique := paths[:0]
	seen := map[string]bool{}
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		key, err := filepath.EvalSymlinks(abs)
		if errors.Is(err, os.ErrNotExist) {
			key = abs
		} else if err != nil {
			return nil, err
		}
		if !seen[key] {
			seen[key] = true
			unique = append(unique, abs)
		}
	}
	return unique, nil
}

// kubectl also creates PATH.lock exclusively while changing a kubeconfig.
// Hold it only across the read, edit and rename, including during cleanup.
func lockKubeconfig(ctx context.Context, path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock := path + ".lock"
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			f.Close()
			return func() { os.Remove(lock) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for kubeconfig lock %s: %w", lock, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// All files participate in name lookup. Only the first, which takes
// precedence in kubectl, receives this command's changes.
func loadKubeconfigs(paths []string) ([]kubeConfig, []byte, error) {
	configs := make([]kubeConfig, len(paths))
	var first []byte
	for i, path := range paths {
		data, err := readClientConfig(path)
		if err != nil {
			return nil, nil, err
		}
		if i == 0 {
			first = data
		}
		// An empty file is usable too. Check for trailing documents before
		// editing a file that may hold more than a kubeconfig.
		var documents []kubeConfig
		if err := yaml.Load(data, &documents, yaml.WithAllDocuments()); err != nil {
			return nil, nil, fmt.Errorf("read kubeconfig %s: %w", path, err)
		}
		switch len(documents) {
		case 0:
			continue
		case 1:
			configs[i] = documents[0]
		default:
			return nil, nil, fmt.Errorf("kubeconfig %s contains multiple YAML documents", path)
		}
		cfg := &configs[i]
		if cfg.Kind != "" && cfg.Kind != "Config" || cfg.Version != "" && cfg.Version != "v1" {
			return nil, nil, fmt.Errorf("%s is not a v1 kubeconfig", path)
		}
	}
	return configs, first, nil
}

func hasKubeName(entries []kubeEntry, name string) bool {
	return slices.ContainsFunc(entries, func(e kubeEntry) bool { return e["name"] == name })
}

// Edit the original YAML tree so comments, aliases and plugin settings
// on the user's other entries survive a context switch.
func (cfg *kubeConfig) marshalContext(source []byte, name string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(source, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return yaml.Marshal(cfg)
	}
	root := doc.Content[0]
	field := func(key string) *yaml.Node {
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value == key {
				return root.Content[i+1]
			}
		}
		return nil
	}
	add := func(key string, value *yaml.Node) {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
	}
	for _, pair := range [][2]string{{"apiVersion", cfg.Version}, {"kind", cfg.Kind}, {"current-context", cfg.Current}} {
		value := field(pair[0])
		if value == nil {
			if pair[1] == "" {
				continue
			}
			value = &yaml.Node{}
			add(pair[0], value)
		}
		if value.Value != pair[1] || value.Kind != yaml.ScalarNode {
			value.SetString(pair[1])
		}
	}
	for _, section := range []struct {
		key     string
		entries []kubeEntry
	}{{"clusters", cfg.Clusters}, {"users", cfg.Users}, {"contexts", cfg.Contexts}} {
		list := field(section.key)
		at := slices.IndexFunc(section.entries, func(e kubeEntry) bool { return e["name"] == name })
		if list == nil {
			if at < 0 {
				continue
			}
			// A YAML merge key can supply entries without a field here.
			// Keep those entries when making this sequence explicit.
			list = &yaml.Node{}
			if err := list.Encode(section.entries); err != nil {
				return nil, err
			}
			add(section.key, list)
			continue
		}
		// An aliased list is shared. Give this field its own sequence
		// before adding or removing a member.
		if list.Kind == yaml.AliasNode {
			children := slices.Clone(list.Alias.Content)
			*list = yaml.Node{Kind: yaml.SequenceNode, Content: children}
		}
		found := false
		for i, n := range list.Content {
			var item struct{ Name string }
			if err := n.Decode(&item); err != nil {
				return nil, err
			}
			if item.Name == name {
				found = true
				if at < 0 {
					list.Content = slices.Delete(list.Content, i, i+1)
				}
				break
			}
		}
		if at >= 0 && !found {
			var n yaml.Node
			if err := n.Encode(section.entries[at]); err != nil {
				return nil, err
			}
			list.Kind, list.Tag = yaml.SequenceNode, "!!seq"
			list.Content = append(list.Content, &n)
		}
	}
	return yaml.Marshal(&doc)
}

func availableKubeContext(paths []string, name string) ([]kubeConfig, []byte, error) {
	configs, original, err := loadKubeconfigs(paths)
	if err != nil {
		return nil, nil, err
	}
	for _, cfg := range configs {
		if hasKubeName(cfg.Contexts, name) || hasKubeName(cfg.Clusters, name) || hasKubeName(cfg.Users, name) {
			return nil, nil, fmt.Errorf("kubeconfig already contains %q: choose another --name, or if a run that did not stop cleanly left it, remove it with\n  kubectl config delete-context %[1]s; kubectl config delete-cluster %[1]s; kubectl config delete-user %[1]s", name)
		}
	}
	return configs, original, nil
}

func kubeContextHistory(configs []kubeConfig, previous string) []any {
	if previous == "" {
		return nil
	}
	for _, cfg := range configs {
		for _, entry := range cfg.Contexts {
			if entry["name"] != previous {
				continue
			}
			body, _ := entry["context"].(map[string]any)
			extensions, _ := body["extensions"].([]any)
			for _, value := range extensions {
				ext, _ := value.(map[string]any)
				if ext["name"] == contextHistoryKey {
					data, _ := ext["extension"].(map[string]any)
					return contextHistory(previous, data["names"])
				}
			}
			return contextHistory(previous, nil)
		}
	}
	return contextHistory(previous, nil)
}

// selectKubeContext constructs the host entries from the three certificate
// fields. Nothing else from the node image's admin.conf reaches kubectl.
func selectKubeContext(ctx context.Context, paths []string, name, server string, creds clusterCredentials) (func() error, error) {
	path := paths[0]
	unlock, err := lockKubeconfig(ctx, path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	configs, original, err := availableKubeContext(paths, name)
	if err != nil {
		return nil, err
	}
	cluster := kubeEntry{"name": name, "cluster": map[string]any{"server": server, "certificate-authority-data": creds.CA}}
	user := kubeEntry{"name": name, "user": map[string]any{"client-certificate-data": creds.Cert, "client-key-data": creds.Key}}
	cfg := &configs[0]
	previous := cfg.Current
	history := kubeContextHistory(configs, previous)
	body := map[string]any{"cluster": name, "user": name}
	if len(history) != 0 {
		body["extensions"] = []any{map[string]any{"name": contextHistoryKey, "extension": map[string]any{"names": history}}}
	}
	entry := kubeEntry{"name": name, "context": body}
	cfg.Version, cfg.Kind, cfg.Current = "v1", "Config", name
	cfg.Clusters, cfg.Users, cfg.Contexts = append(cfg.Clusters, cluster), append(cfg.Users, user), append(cfg.Contexts, entry)
	installed, err := cfg.marshalContext(original, name)
	if err != nil {
		return nil, err
	}
	if err := replaceClientConfig(path, installed); err != nil {
		return nil, err
	}
	return func() error {
		unlock, err := lockKubeconfig(context.Background(), path)
		if err != nil {
			return err
		}
		defer unlock()
		configs, current, err := loadKubeconfigs(paths)
		if err != nil || current == nil {
			return err
		}
		cfg := &configs[0]
		remove := func(entries []kubeEntry, own kubeEntry) []kubeEntry {
			return slices.DeleteFunc(entries, func(e kubeEntry) bool { return reflect.DeepEqual(e, own) })
		}
		cfg.Contexts = remove(cfg.Contexts, entry)
		// A newly added or edited context may now use these credentials.
		var usesCluster, usesUser bool
		names := map[string]bool{}
		for _, source := range configs {
			for _, e := range source.Contexts {
				if n, ok := e["name"].(string); ok {
					names[n] = true
				}
				body, _ := e["context"].(map[string]any)
				usesCluster = usesCluster || body["cluster"] == name
				usesUser = usesUser || body["user"] == name
			}
		}
		if !usesCluster {
			cfg.Clusters = remove(cfg.Clusters, cluster)
		}
		if !usesUser {
			cfg.Users = remove(cfg.Users, user)
		}
		if cfg.Current == name && !names[name] {
			cfg.Current = ""
			for _, n := range history {
				if prior := n.(string); names[prior] {
					cfg.Current = prior
					break
				}
			}
		}
		if bytes.Equal(current, installed) && !usesCluster && !usesUser && cfg.Current == previous {
			return replaceClientConfig(path, original)
		}
		data, err := cfg.marshalContext(current, name)
		if err != nil {
			return err
		}
		return replaceClientConfig(path, data)
	}, nil
}
