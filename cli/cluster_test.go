package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestClusterRunOptions(t *testing.T) {
	t.Setenv("TIMMY_CLUSTER_NODE_REPOSITORY", "mirror.example.com/docker/kindest/node")
	for _, tc := range []struct{ flags, repo string }{
		{"", "mirror.example.com/docker/kindest/node"},
		{"--node-repository localhost:5000/other/node", "localhost:5000/other/node"},
	} {
		o, err := parseClusterRun(strings.Fields(tc.flags), io.Discard, "timmy cluster")
		if err != nil || o.image != tc.repo+"@"+strings.Split(nodeImageVersion, "@")[1] || o.size != (guestSize{2, 4 << 30}) {
			t.Errorf("%q: %+v, %v", tc.flags, o, err)
		}
	}
	for _, flags := range []string{"--name ../a", "--name Upper", "--node-repository bad:latest", "--node-repository https://mirror.example.com/x", "--memory 128m", "--api-port 65536", "unexpected"} {
		if _, err := parseClusterRun(strings.Fields(flags), io.Discard, "timmy cluster"); err == nil {
			t.Errorf("accepted %s", flags)
		}
	}
}

const priorKubeconfig = `# managed by the developer
apiVersion: v1
kind: Config
current-context: work
contexts:
- name: work
  context: {cluster: elsewhere}
preferences: {colors: true}
`

func TestKubeContextRestore(t *testing.T) {
	creds := clusterCredentials{CA: "ca", Cert: "cert", Key: "key"}
	for _, original := range [][]byte{nil, {}, []byte(priorKubeconfig)} {
		path := filepath.Join(t.TempDir(), "config")
		if original != nil {
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
		}
		paths := []string{path}
		restore, err := selectKubeContext(t.Context(), paths, "dev", "https://127.0.0.1:1234", creds)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err := loadKubeconfigs(paths)
		if err != nil || cfg[0].Current != "dev" || !hasKubeName(cfg[0].Clusters, "dev") {
			t.Fatalf("select: %v, %v", cfg, err)
		}
		if _, err := selectKubeContext(t.Context(), paths, "dev", "another", creds); err == nil {
			t.Fatal("a second run took over an existing context")
		}
		if err := restore(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if !bytes.Equal(original, got) || (original == nil) != errors.Is(err, os.ErrNotExist) {
			t.Fatalf("restore: %q, %v", got, err)
		}
	}
}

func TestKubeContextEditsDuringRun(t *testing.T) {
	for _, switched := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "config")
		paths := []string{path}
		if err := os.WriteFile(path, []byte(priorKubeconfig), 0600); err != nil {
			t.Fatal(err)
		}
		restore, err := selectKubeContext(t.Context(), paths, "dev", "https://127.0.0.1:1234", clusterCredentials{CA: "ca", Cert: "cert", Key: "key"})
		if err != nil {
			t.Fatal(err)
		}
		configs, _, err := loadKubeconfigs(paths)
		if err != nil {
			t.Fatal(err)
		}
		cfg := &configs[0]
		cfg.Clusters = append(cfg.Clusters, kubeEntry{"name": "later", "cluster": map[string]any{"server": "https://other"}})
		cfg.Contexts = append(cfg.Contexts, kubeEntry{"name": "later", "context": map[string]any{"cluster": "later", "user": "dev"}})
		want := "work"
		if switched {
			cfg.Current, want = "later", "later"
		}
		edited, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, edited, 0600); err != nil {
			t.Fatal(err)
		}
		if err := restore(); err != nil {
			t.Fatal(err)
		}
		configs, _, err = loadKubeconfigs(paths)
		if err != nil {
			t.Fatal(err)
		}
		cfg = &configs[0]
		if cfg.Current != want || !hasKubeName(cfg.Contexts, "work") || !hasKubeName(cfg.Contexts, "later") ||
			!hasKubeName(cfg.Clusters, "later") || hasKubeName(cfg.Contexts, "dev") || hasKubeName(cfg.Clusters, "dev") ||
			!hasKubeName(cfg.Users, "dev") || cfg.Other["preferences"].Kind == 0 {
			t.Fatalf("edits during run: %+v", cfg)
		}
	}
}

func TestKubeconfigSearchPath(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	t.Setenv("KUBECONFIG", strings.Join([]string{first, second, first}, string(os.PathListSeparator)))
	paths, err := kubeconfigPaths("")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte(priorKubeconfig), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := selectKubeContext(t.Context(), paths, "work", "new", clusterCredentials{}); err == nil {
		t.Fatal("shadowed a context from the second file")
	}
	restore, err := selectKubeContext(t.Context(), paths, "new", "new", clusterCredentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary first file: %v", err)
	}
	if data, err := os.ReadFile(second); err != nil || string(data) != priorKubeconfig {
		t.Fatal("changed the second kubeconfig", err)
	}
}

func TestKubeContextsStopOutOfOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(priorKubeconfig), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{path}
	first, err := selectKubeContext(t.Context(), paths, "first", "first", clusterCredentials{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := selectKubeContext(t.Context(), paths, "second", "second", clusterCredentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first(); err != nil {
		t.Fatal(err)
	}
	if err := second(); err != nil {
		t.Fatal(err)
	}
	configs, _, err := loadKubeconfigs(paths)
	if err != nil || configs[0].Current != "work" || len(configs[0].Contexts) != 1 {
		t.Fatalf("after both clusters stopped: %+v, %v", configs, err)
	}
}

func TestInvalidKubeconfigUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	original := priorKubeconfig + "---\nkind: Config\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := selectKubeContext(t.Context(), []string{path}, "dev", "server", clusterCredentials{}); err == nil {
		t.Fatal("accepted a multi-document kubeconfig")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatalf("changed invalid kubeconfig: %v", err)
	}
}

func TestKubeconfigPreservesUserYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	source := priorKubeconfig + `clusters:
- name: elsewhere
  cluster:
    server: &address https://localhost:1 # keep this note
server-copy: *address
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	restore, err := selectKubeContext(t.Context(), []string{path}, "dev", "server", clusterCredentials{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte("new-setting: 12 # added while running\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# keep this note", "&address", "*address", "# added while running"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("missing %q in %s", want, data)
		}
	}
}
