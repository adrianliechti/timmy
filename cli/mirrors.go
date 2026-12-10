package cli

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"go.yaml.in/yaml/v4"
)

// timmyConfig is config.yaml in the storage directory.
type timmyConfig struct {
	// Mirrors maps a registry or a repository to where timmy pulls its
	// images from instead, such as docker.io to an Artifactory remote.
	Mirrors map[string]string `yaml:"mirrors"`
}

// registryMirror replaces the prefix from of an image's name with to. Both
// are normalized: a registry such as docker.io, or a repository such as
// docker.io/library/postgres, optionally below a path of the registry.
type registryMirror struct{ from, to string }

// registryMirrors are the mirrors, the longest prefix first.
type registryMirrors []registryMirror

// loadMirrors reads the mirrors of config.yaml and of TIMMY_MIRRORS, a
// comma-separated list of FROM=TO. Those of the variable take precedence.
func loadMirrors() (registryMirrors, error) {
	merged := map[string]string{}
	add := func(origin, from, to string) error {
		f, err := mirrorPrefix(from)
		if err != nil {
			return fmt.Errorf("%s: %w", origin, err)
		}
		t, err := mirrorPrefix(to)
		if err != nil {
			return fmt.Errorf("%s: %w", origin, err)
		}
		// A repository needs a repository: the rest of the name is empty.
		if strings.Contains(f, "/") && !strings.Contains(t, "/") {
			return fmt.Errorf("%s: mirror %s of the repository %s names no repository", origin, to, from)
		}
		merged[f] = t
		return nil
	}
	state, err := stateDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(state, "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(data) != 0 {
		var cfg timmyConfig
		if err := yaml.Load(data, &cfg, yaml.WithKnownFields()); err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		for from, to := range cfg.Mirrors {
			if err := add(path, from, to); err != nil {
				return nil, err
			}
		}
	}
	for entry := range strings.SplitSeq(os.Getenv("TIMMY_MIRRORS"), ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		from, to, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("TIMMY_MIRRORS: invalid entry %q, expected FROM=TO", entry)
		}
		if err := add("TIMMY_MIRRORS", from, to); err != nil {
			return nil, err
		}
	}
	mirrors := make(registryMirrors, 0, len(merged))
	for from, to := range merged {
		mirrors = append(mirrors, registryMirror{from, to})
	}
	slices.SortFunc(mirrors, func(a, b registryMirror) int {
		return cmp.Or(cmp.Compare(len(b.from), len(a.from)), strings.Compare(a.from, b.from))
	})
	return mirrors, nil
}

// mirrorPrefix normalizes a registry, such as docker.io or localhost:5000,
// or a repository, such as postgres or ghcr.io/org, as Docker names them:
// postgres is docker.io/library/postgres.
func mirrorPrefix(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "/")
	invalid := fmt.Errorf("invalid mirror %q, expected a registry or a repository without a tag or digest", s)
	if strings.Contains(s, "://") {
		return "", invalid
	}
	// A first component with a dot or a port, or localhost, is a registry,
	// as it is in an image's name.
	if !strings.Contains(s, "/") && (strings.ContainsAny(s, ".:") || s == "localhost") {
		ref, err := reference.ParseNormalizedNamed(s + "/x")
		if err != nil {
			return "", invalid
		}
		return reference.Domain(ref), nil
	}
	ref, err := reference.ParseNormalizedNamed(s)
	if err != nil || !reference.IsNameOnly(ref) {
		return "", invalid
	}
	return ref.Name(), nil
}

// rewrite returns where to pull image from: the image of the mirror with the
// longest prefix of its name, with the same tag and digest, or else image.
func (mirrors registryMirrors) rewrite(image string) string {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return image
	}
	name := ref.Name()
	for _, m := range mirrors {
		if name != m.from && !strings.HasPrefix(name, m.from+"/") {
			continue
		}
		mirrored := m.to + name[len(m.from):]
		if tagged, ok := ref.(reference.Tagged); ok {
			mirrored += ":" + tagged.Tag()
		}
		if digested, ok := ref.(reference.Digested); ok {
			mirrored += "@" + digested.Digest().String()
		}
		return mirrored
	}
	return image
}

// registries returns the mirrors of whole registries, by registry, as host
// and path: what BuildKit and containerd can use. They have no mirrors for
// a single repository.
func (mirrors registryMirrors) registries() map[string]string {
	hosts := map[string]string{}
	for _, m := range mirrors {
		if !strings.Contains(m.from, "/") {
			hosts[m.from] = m.to
		}
	}
	return hosts
}

// buildkitRegistries is the part of buildkitd.toml that sends the pulls of
// a build to the mirrors of whole registries. BuildKit falls back to the
// registry itself if a mirror fails.
func (mirrors registryMirrors) buildkitRegistries() []byte {
	hosts := mirrors.registries()
	var b strings.Builder
	for _, from := range slices.Sorted(maps.Keys(hosts)) {
		fmt.Fprintf(&b, "[registry.%q]\n  mirrors = [%q]\n", from, hosts[from])
	}
	return []byte(b.String())
}

// containerdRegistries is a script for a Kubernetes node that writes a
// hosts.toml for containerd for each mirror of a whole registry.
func (mirrors registryMirrors) containerdRegistries() []byte {
	hosts := mirrors.registries()
	var b strings.Builder
	for _, from := range slices.Sorted(maps.Keys(hosts)) {
		host, path, _ := strings.Cut(hosts[from], "/")
		// A mirror below a path of its registry takes the path in place
		// of /v2, and so needs the whole path.
		url, override := "https://"+host, ""
		if path != "" {
			url, override = "https://"+host+"/v2/"+path, "  override_path = true\n"
		}
		toml := fmt.Sprintf("[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n%s", url, override)
		dir := "/etc/containerd/certs.d/" + from
		fmt.Fprintf(&b, "mkdir -p %s\nprintf '%%s' %s >%s/hosts.toml\n", shQuote(dir), shQuote(toml), shQuote(dir))
	}
	return []byte(b.String())
}
