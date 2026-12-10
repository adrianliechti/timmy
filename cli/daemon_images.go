package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/registry"
)

// The daemon's images are those of the store of timmy: an OCI layout below
// images in the state directory. An image's ID is the digest of what its name
// stands for there, an index of its platforms or the manifest of one, as in
// Docker with containerd's store.

func (d *daemon) imagesDir() string { return filepath.Join(d.state, "images") }

// localImage finds an image of the store, by name or ID, and its variant for
// platform, or with none the host's and else the other's.
func (d *daemon) localImage(raw string, platform *v1.Platform) (v1.Descriptor, v1.Image, error) {
	idx, err := openStore(d.imagesDir())
	if err != nil {
		return v1.Descriptor{}, nil, err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return v1.Descriptor{}, nil, err
	}
	ref, err := localReference(raw)
	if err != nil {
		return v1.Descriptor{}, nil, badRequest("invalid reference format: %v", err)
	}
	desc, err := findImage(catalog.Manifests, ref)
	if errors.Is(err, errNoImage) {
		return desc, nil, notFound("No such image: %s", raw)
	}
	if err != nil {
		return desc, nil, err
	}
	want := hostPlatform()
	if platform != nil {
		want = *platform
	}
	img, err := platformImage(idx, desc, want, "")
	if platform == nil && (errors.Is(err, errPlatform) || errors.Is(err, os.ErrNotExist)) {
		img, err = platformImage(idx, desc, otherPlatform(want), "")
	}
	if errors.Is(err, errPlatform) || errors.Is(err, os.ErrNotExist) {
		return desc, nil, notFound("image with reference %s was found but does not provide the specified platform (%s)", raw, want.String())
	}
	return desc, img, err
}

// anyVariant is the image of a catalog entry that a client most likely
// means: the host's platform, the other, or whichever the store holds.
func anyVariant(idx v1.ImageIndex, d v1.Descriptor) (v1.Image, error) {
	for _, p := range []v1.Platform{hostPlatform(), otherPlatform(hostPlatform())} {
		if img, err := platformImage(idx, d, p, ""); err == nil {
			return img, nil
		}
	}
	var variants []imageVariant
	if err := imageVariants(idx, d, &variants); err != nil {
		return nil, err
	}
	for _, v := range variants {
		if img, err := platformImage(idx, d, v.Platform, ""); err == nil {
			return img, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errNoImage, d.Digest)
}

// imageGroup is an image of the store with all of its names.
type imageGroup struct {
	desc  v1.Descriptor
	names []string // Full references, sorted.
}

func (g imageGroup) repoTags() []string {
	tags := []string{}
	for _, n := range g.names {
		if ref, err := reference.ParseNormalizedNamed(n); err == nil {
			if _, ok := ref.(reference.Tagged); ok {
				tags = append(tags, reference.FamiliarString(ref))
			}
		}
	}
	return tags
}

func (g imageGroup) repoDigests() []string {
	digests := []string{}
	for _, n := range g.names {
		if ref, err := reference.ParseNormalizedNamed(n); err == nil {
			digest := reference.FamiliarName(ref) + "@" + g.desc.Digest.String()
			if !slices.Contains(digests, digest) {
				digests = append(digests, digest)
			}
		}
	}
	return digests
}

// imageGroups are the images of the store, each once.
func imageGroups(catalog *v1.IndexManifest) []imageGroup {
	var groups []imageGroup
	for _, d := range catalog.Manifests {
		i := slices.IndexFunc(groups, func(g imageGroup) bool { return g.desc.Digest == d.Digest })
		if i < 0 {
			groups = append(groups, imageGroup{desc: d})
			i = len(groups) - 1
		}
		if n := d.Annotations[imageName]; n != "" {
			groups[i].names = append(groups[i].names, n)
		}
	}
	for i := range groups {
		slices.Sort(groups[i].names)
	}
	return groups
}

// imageUsers counts the containers of each image.
func (d *daemon) imageUsers() map[string][]string {
	users := map[string][]string{}
	for _, c := range d.containerList() {
		c.mu.Lock()
		users[c.rec.ImageID] = append(users[c.rec.ImageID], c.rec.ID)
		c.mu.Unlock()
	}
	return users
}

func (d *daemon) listImagesRequest(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	dir := d.imagesDir()
	idx, err := openStore(dir)
	if err != nil {
		return err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	users := d.imageUsers()
	list := []image.Summary{}
	for _, g := range imageGroups(catalog) {
		info, err := describeImage(dir, g.desc)
		if err != nil {
			continue
		}
		s := image.Summary{
			ID: g.desc.Digest.String(), RepoTags: g.repoTags(), RepoDigests: g.repoDigests(),
			Size: info.Size, Containers: int64(len(users[g.desc.Digest.String()])), Labels: map[string]string{},
		}
		if info.Created != nil {
			s.Created = info.Created.Unix()
		}
		if img, err := anyVariant(idx, g.desc); err == nil {
			if config, err := img.ConfigFile(); err == nil && config.Config.Labels != nil {
				s.Labels = config.Config.Labels
			}
		}
		dangling := len(g.names) == 0
		if !f.match("dangling", func(v string) bool { return (v == "true" || v == "1") == dangling }) ||
			!f.match("reference", func(v string) bool { return matchReference(g.names, v) }) ||
			!f.labels(s.Labels) {
			continue
		}
		list = append(list, s)
	}
	slices.SortStableFunc(list, func(a, b image.Summary) int { return cmp.Compare(b.Created, a.Created) })
	writeJSON(w, http.StatusOK, list)
	return nil
}

// matchReference matches the reference filter of an image list: a pattern
// of the familiar names, with or without the tag.
func matchReference(names []string, pattern string) bool {
	for _, n := range names {
		ref, err := reference.ParseNormalizedNamed(n)
		if err != nil {
			continue
		}
		for _, candidate := range []string{reference.FamiliarString(ref), reference.FamiliarName(ref), ref.String(), ref.Name()} {
			if ok, _ := path.Match(pattern, candidate); ok {
				return true
			}
		}
	}
	return false
}

// findStored finds an image of the store by name or ID, with all of its
// names.
func (d *daemon) findStored(raw string) (v1.ImageIndex, imageGroup, error) {
	idx, err := openStore(d.imagesDir())
	if err != nil {
		return nil, imageGroup{}, err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return nil, imageGroup{}, err
	}
	ref, err := localReference(raw)
	if err != nil {
		return nil, imageGroup{}, notFound("No such image: %s", raw)
	}
	desc, err := findImage(catalog.Manifests, ref)
	if errors.Is(err, errNoImage) {
		return nil, imageGroup{}, notFound("No such image: %s", raw)
	}
	if err != nil {
		return nil, imageGroup{}, err
	}
	for _, g := range imageGroups(catalog) {
		if g.desc.Digest == desc.Digest {
			return idx, g, nil
		}
	}
	return idx, imageGroup{desc: desc}, nil
}

// imageInspect is Docker's image inspect, with the config of the image as
// the store has it.
type imageInspect struct {
	ID            string `json:"Id"`
	RepoTags      []string
	RepoDigests   []string
	Parent        string
	Comment       string
	Created       string `json:",omitempty"`
	DockerVersion string
	Author        string
	Config        v1.Config
	Architecture  string
	Variant       string `json:",omitempty"`
	Os            string
	Size          int64
	GraphDriver   struct {
		Name string
		Data map[string]string
	}
	RootFS struct {
		Type   string
		Layers []string
	}
	Metadata struct {
		LastTagTime string `json:",omitempty"`
	}
	Descriptor v1.Descriptor
}

func (d *daemon) inspectImage(w http.ResponseWriter, r *http.Request, raw string) error {
	idx, g, err := d.findStored(raw)
	if err != nil {
		return err
	}
	img, err := anyVariant(idx, g.desc)
	if err != nil {
		return notFound("No such image: %s", raw)
	}
	config, err := img.ConfigFile()
	if err != nil {
		return err
	}
	info, err := describeImage(d.imagesDir(), g.desc)
	if err != nil {
		return err
	}
	i := imageInspect{
		ID: g.desc.Digest.String(), RepoTags: g.repoTags(), RepoDigests: g.repoDigests(), Author: config.Author,
		Config: config.Config, Architecture: config.Architecture, Variant: config.Variant, Os: config.OS,
		Size: info.Size, Descriptor: g.desc, DockerVersion: config.DockerVersion,
	}
	if !config.Created.IsZero() {
		i.Created = dockerTime(config.Created.Time)
	}
	i.Descriptor.Annotations = nil
	i.GraphDriver.Name, i.GraphDriver.Data = "timmy", map[string]string{}
	i.RootFS.Type = "layers"
	for _, diff := range config.RootFS.DiffIDs {
		i.RootFS.Layers = append(i.RootFS.Layers, diff.String())
	}
	if i.Config.Labels == nil {
		i.Config.Labels = map[string]string{}
	}
	writeJSON(w, http.StatusOK, i)
	return nil
}

func (d *daemon) imageHistory(w http.ResponseWriter, r *http.Request, raw string) error {
	idx, g, err := d.findStored(raw)
	if err != nil {
		return err
	}
	img, err := anyVariant(idx, g.desc)
	if err != nil {
		return notFound("No such image: %s", raw)
	}
	config, err := img.ConfigFile()
	if err != nil {
		return err
	}
	layers, _ := img.Layers()
	history := []image.HistoryResponseItem{}
	layer := 0
	for _, h := range config.History {
		item := image.HistoryResponseItem{ID: "<missing>", Created: h.Created.Unix(), CreatedBy: h.CreatedBy, Comment: h.Comment, Tags: []string{}}
		if !h.EmptyLayer && layer < len(layers) {
			if size, err := layers[layer].Size(); err == nil {
				item.Size = size
			}
			layer++
		}
		history = append(history, item)
	}
	slices.Reverse(history)
	if len(history) > 0 {
		history[0].ID, history[0].Tags = g.desc.Digest.String(), g.repoTags()
	}
	writeJSON(w, http.StatusOK, history)
	return nil
}

// registryAuth reads the credentials that a client sends for the registry
// of image, with the daemon's own for when it sends none, and for other
// registries, such as a mirror's.
func (d *daemon) registryAuth(r *http.Request, image string) authn.Keychain {
	own := d.cmd.registryKeychain()
	header := r.Header.Get("X-Registry-Auth")
	ref, err := name.ParseReference(image)
	if header == "" || err != nil {
		return own
	}
	data, err := base64.URLEncoding.DecodeString(header)
	if err != nil {
		data, err = base64.StdEncoding.DecodeString(header)
	}
	var auth registry.AuthConfig
	if err != nil || json.Unmarshal(data, &auth) != nil || (auth.Username == "" && auth.Password == "" && auth.Auth == "" && auth.IdentityToken == "" && auth.RegistryToken == "") {
		return own
	}
	return clientKeychain{authn.AuthConfig{Username: auth.Username, Password: auth.Password, Auth: auth.Auth, IdentityToken: auth.IdentityToken, RegistryToken: auth.RegistryToken},
		ref.Context().RegistryStr(), own}
}

// clientKeychain is the credentials that a client sent with a request, for
// the one registry that the request names.
type clientKeychain struct {
	auth     authn.AuthConfig
	registry string
	others   authn.Keychain
}

func (k clientKeychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	if res.RegistryStr() != k.registry {
		return k.others.Resolve(res)
	}
	return authn.FromConfig(k.auth), nil
}

// progress writes the JSON messages of a pull or a push as they come.
type progress struct {
	enc *json.Encoder
}

func newProgress(w http.ResponseWriter) progress {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	out := newFlushWriter(w)
	out.rc.Flush()
	return progress{jsonEncoder(out)}
}

func (p progress) status(id, format string, args ...any) {
	m := map[string]any{"status": fmt.Sprintf(format, args...)}
	if id != "" {
		m["id"] = id
	}
	p.enc.Encode(m)
}

func (p progress) fail(err error) {
	p.enc.Encode(map[string]any{"errorDetail": map[string]string{"message": err.Error()}, "error": err.Error()})
}

// registryError says what went wrong with a registry as Docker says it.
func registryError(ref string, err error) error {
	var t *transport.Error
	if errors.As(err, &t) && (t.StatusCode == http.StatusNotFound || t.StatusCode == http.StatusUnauthorized || t.StatusCode == http.StatusForbidden) {
		return notFound("pull access denied for %s, repository does not exist or may require 'docker login': %v", ref, err)
	}
	return err
}

// pullRequest pulls an image, for the platform that the client names or
// else the host's, or the other's where the image has none for the host.
func (d *daemon) pullRequest(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if q.Get("fromSrc") != "" {
		return notImplemented("importing a file system (docker import)")
	}
	from, tag := q.Get("fromImage"), q.Get("tag")
	if from == "" {
		return badRequest("fromImage is required")
	}
	raw := from
	switch {
	case strings.HasPrefix(tag, "sha256:"):
		raw += "@" + tag
	case tag != "":
		raw += ":" + tag
	}
	ref, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return badRequest("invalid reference format: %v", err)
	}
	ref = reference.TagNameOnly(ref)
	platforms := []v1.Platform{hostPlatform(), otherPlatform(hostPlatform())}
	if p := q.Get("platform"); p != "" {
		chosen, err := imagePlatform(p)
		if err != nil {
			return badRequest("%v", err)
		}
		platforms = []v1.Platform{chosen}
	}
	cmd := Command{Name: d.cmd.Name, Stdout: io.Discard, Stderr: io.Discard, keychain: d.registryAuth(r, ref.String())}
	p := newProgress(w)
	familiar := reference.FamiliarString(ref)
	id := tag
	if tagged, ok := ref.(reference.Tagged); ok {
		id = tagged.Tag()
	}
	p.status(id, "Pulling from %s", reference.Path(ref))
	img, err := cmd.pullImage(r.Context(), d.state, ref.String(), platforms...)
	if err != nil {
		p.fail(registryError(familiar, err))
		return nil
	}
	if digest, err := img.Digest(); err == nil {
		p.status("", "Digest: %s", digest)
	}
	p.status("", "Status: Image is up to date for %s", familiar)
	d.events.publish(events.ImageEventType, events.ActionPull, ref.String(), map[string]string{"name": ref.String()})
	return nil
}

func (d *daemon) tagImage(w http.ResponseWriter, r *http.Request, raw string) error {
	_, g, err := d.findStored(raw)
	if err != nil {
		return err
	}
	repo, tag := r.URL.Query().Get("repo"), r.URL.Query().Get("tag")
	target := repo
	if tag != "" {
		target += ":" + tag
	}
	full, err := imageTag(target)
	if err != nil {
		return badRequest("%v", err)
	}
	if _, err := saveLayout(r.Context(), d.imagesDir(), "", []v1.Descriptor{namedDescriptor(g.desc, full)}); err != nil {
		return err
	}
	d.events.publish(events.ImageEventType, events.ActionTag, g.desc.Digest.String(), map[string]string{"name": full})
	w.WriteHeader(http.StatusCreated)
	return nil
}

// deleteImage removes a name of an image, or with an ID all of them, and an
// image that is left without a name. An image that a container has keeps
// its files, without a name, when it is forced; else it is not removed.
func (d *daemon) deleteImage(ctx context.Context, raw string, force bool) ([]image.DeleteResponse, error) {
	dir := d.imagesDir()
	lock, err := lockStore(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	idx, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	ref := raw
	if !imageID.MatchString(raw) {
		if ref, err = localReference(raw); err != nil {
			return nil, badRequest("invalid reference format: %v", err)
		}
	}
	targets, err := removalTargets(catalog.Manifests, ref)
	if errors.Is(err, errNoImage) {
		return nil, notFound("No such image: %s", raw)
	}
	if err != nil {
		return nil, err
	}
	named := 0
	for _, t := range targets {
		if t.Annotations[imageName] != "" {
			named++
		}
	}
	if imageID.MatchString(raw) && named > 1 && !force {
		return nil, conflict("conflict: unable to delete %s (must be forced) - image is referenced in multiple repositories", raw)
	}
	for _, t := range targets {
		catalog.Manifests = slices.DeleteFunc(catalog.Manifests, func(d v1.Descriptor) bool {
			return d.Digest == t.Digest && d.Annotations[imageName] == t.Annotations[imageName]
		})
	}
	users := d.imageUsers()
	var resp []image.DeleteResponse
	for _, t := range targets {
		if n := t.Annotations[imageName]; n != "" {
			resp = append(resp, image.DeleteResponse{Untagged: familiarImage(n)})
		}
	}
	var deleted []v1.Hash
	for _, t := range targets {
		if slices.Contains(deleted, t.Digest) || slices.ContainsFunc(catalog.Manifests, func(d v1.Descriptor) bool { return d.Digest == t.Digest }) {
			continue
		}
		if using := users[t.Digest.String()]; len(using) > 0 {
			if !force {
				return nil, conflict("conflict: unable to remove repository reference %q (must force) - container %s is using its referenced image %s", raw, using[0][:12], t.Digest.Hex[:12])
			}
			// The container's image stays, without a name.
			catalog.Manifests = append(catalog.Manifests, namedDescriptor(t, ""))
			continue
		}
		deleted = append(deleted, t.Digest)
		resp = append(resp, image.DeleteResponse{Deleted: t.Digest.String()})
	}
	keep := map[v1.Hash]bool{}
	if err := storedBlobs(dir, catalog.Manifests, func(d v1.Descriptor) { keep[d.Digest] = true }); err != nil {
		return nil, err
	}
	if err := writeCatalog(dir, catalog); err != nil {
		return nil, err
	}
	sweep(filepath.Join(dir, "blobs"), "", keep)
	sweepRootfs(d.state, keep)
	for _, r := range resp {
		if r.Untagged != "" {
			d.events.publish(events.ImageEventType, events.ActionUnTag, r.Untagged, map[string]string{"name": r.Untagged})
		} else {
			d.events.publish(events.ImageEventType, events.ActionDelete, r.Deleted, map[string]string{"name": r.Deleted})
		}
	}
	return resp, nil
}

func (d *daemon) deleteImageRequest(w http.ResponseWriter, r *http.Request, raw string) error {
	resp, err := d.deleteImage(r.Context(), raw, boolParam(r, "force"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

// pruneImages removes the images without a name, or with dangling=false
// every image, that no container has.
func (d *daemon) pruneImages(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	all := slices.Contains(f["dangling"], "false") || slices.Contains(f["dangling"], "0")
	idx, err := openStore(d.imagesDir())
	if err != nil {
		return err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	users := d.imageUsers()
	report := image.PruneReport{ImagesDeleted: []image.DeleteResponse{}}
	for _, g := range imageGroups(catalog) {
		if len(users[g.desc.Digest.String()]) > 0 || (!all && len(g.names) > 0) {
			continue
		}
		if img, err := anyVariant(idx, g.desc); err == nil {
			if config, err := img.ConfigFile(); err == nil && !f.labels(config.Config.Labels) {
				continue
			}
		}
		info, _ := describeImage(d.imagesDir(), g.desc)
		resp, err := d.deleteImage(r.Context(), g.desc.Digest.String(), true)
		if err != nil {
			continue
		}
		report.ImagesDeleted = append(report.ImagesDeleted, resp...)
		report.SpaceReclaimed += uint64(info.Size)
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}

// saveRequest writes images as an archive that docker load and timmy image
// load read.
func (d *daemon) saveRequest(w http.ResponseWriter, r *http.Request, names []string) error {
	if len(names) == 0 {
		return badRequest("no images to save")
	}
	out := &lazyHeader{w: w, contentType: "application/x-tar"}
	err := Command{Stdout: out}.saveImages(r.Context(), d.imagesDir(), "-", names)
	if err != nil && !out.wrote {
		if errors.Is(err, errNoImage) {
			return notFound("%v", err)
		}
		return err
	}
	return nil
}

// lazyHeader answers with its status once something is written, so that an
// error before can still be answered as one.
type lazyHeader struct {
	w           http.ResponseWriter
	contentType string
	wrote       bool
}

func (l *lazyHeader) Write(p []byte) (int, error) {
	if !l.wrote {
		l.wrote = true
		l.w.Header().Set("Content-Type", l.contentType)
		l.w.WriteHeader(http.StatusOK)
	}
	return l.w.Write(p)
}

// loadRequest reads an archive of images: Docker's, or an OCI layout.
func (d *daemon) loadRequest(w http.ResponseWriter, r *http.Request) error {
	if err := os.MkdirAll(d.state, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(d.state, ".load-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r.Body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := (Command{Stdout: &out, Stderr: io.Discard}).loadImages(r.Context(), d.imagesDir(), f.Name()); err != nil {
		return badRequest("%v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := jsonEncoder(w)
	scanner := bufio.NewScanner(&out)
	for scanner.Scan() {
		line := scanner.Text()
		if loaded, ok := strings.CutPrefix(line, "Loaded image: "); ok {
			line = "Loaded image: " + familiarImage(loaded)
			if strings.HasPrefix(loaded, "sha256:") {
				line = "Loaded image ID: " + loaded
			}
			d.events.publish(events.ImageEventType, events.ActionLoad, loaded, map[string]string{"name": loaded})
		}
		enc.Encode(map[string]string{"stream": line + "\n"})
	}
	return nil
}

// pushRequest pushes a name of an image: all that the store has of it.
func (d *daemon) pushRequest(w http.ResponseWriter, r *http.Request, raw string) error {
	target := raw
	if tag := r.URL.Query().Get("tag"); tag != "" {
		target += ":" + tag
	}
	ref, err := localReference(target)
	if err != nil {
		return badRequest("invalid reference format: %v", err)
	}
	if _, _, err := d.findStored(ref); err != nil {
		return notFound("An image does not exist locally with the tag: %s", reference.FamiliarName(mustNamed(ref)))
	}
	var platform *v1.Platform
	if p := r.URL.Query().Get("platform"); p != "" {
		var pp struct{ OS, Architecture string }
		if json.Unmarshal([]byte(p), &pp) == nil && pp.OS != "" {
			platform = &v1.Platform{OS: pp.OS, Architecture: pp.Architecture}
		}
	}
	var out bytes.Buffer
	cmd := Command{Name: d.cmd.Name, Stdout: &out, Stderr: io.Discard, keychain: d.registryAuth(r, ref)}
	p := newProgress(w)
	named := mustNamed(ref)
	p.status("", "The push refers to repository [%s]", named.Name())
	if err := cmd.pushSaved(r.Context(), d.state, ref, platform); err != nil {
		p.fail(err)
		return nil
	}
	_, digest, _ := strings.Cut(strings.TrimSpace(out.String()), "@")
	tag := "latest"
	if tagged, ok := named.(reference.Tagged); ok {
		tag = tagged.Tag()
	}
	p.status("", "%s: digest: %s", tag, digest)
	p.enc.Encode(map[string]any{"progressDetail": map[string]any{}, "aux": map[string]any{"Tag": tag, "Digest": digest}})
	d.events.publish(events.ImageEventType, events.ActionPush, ref, map[string]string{"name": ref})
	return nil
}

func mustNamed(s string) reference.Named {
	ref, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		ref, _ = reference.ParseNormalizedNamed("invalid")
	}
	return ref
}

// distributionInspect asks the registry what an image is, as docker pull
// and Compose do to compare it with the local one.
func (d *daemon) distributionInspect(w http.ResponseWriter, r *http.Request) error {
	raw := strings.TrimSuffix(r.PathValue("rest"), "/json")
	if _, err := name.ParseReference(raw); err != nil {
		return badRequest("invalid reference format: %v", err)
	}
	mirrors, err := loadMirrors()
	if err != nil {
		return err
	}
	ref, err := name.ParseReference(mirrors.rewrite(raw))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	desc, err := remote.Get(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(d.registryAuth(r, raw)))
	if err != nil {
		return registryError(raw, err)
	}
	type platform struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Variant      string `json:"variant,omitempty"`
	}
	resp := struct {
		Descriptor v1.Descriptor
		Platforms  []platform
	}{Descriptor: desc.Descriptor, Platforms: []platform{}}
	if desc.MediaType.IsIndex() {
		if idx, err := desc.ImageIndex(); err == nil {
			if m, err := idx.IndexManifest(); err == nil {
				for _, child := range m.Manifests {
					if child.Platform != nil && child.Platform.OS != "unknown" {
						resp.Platforms = append(resp.Platforms, platform{child.Platform.Architecture, child.Platform.OS, child.Platform.Variant})
					}
				}
			}
		}
	} else if img, err := desc.Image(); err == nil {
		if config, err := img.ConfigFile(); err == nil {
			resp.Platforms = append(resp.Platforms, platform{config.Architecture, config.OS, config.Variant})
		}
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

// imageRequest routes the requests for an image by name, which may have
// slashes: /images/NAME/json, /images/NAME/tag and so on.
func (d *daemon) imageRequest(w http.ResponseWriter, r *http.Request) error {
	rest := r.PathValue("rest")
	if r.Method == http.MethodDelete {
		return d.deleteImageRequest(w, r, rest)
	}
	i := strings.LastIndexByte(rest, '/')
	if i < 0 {
		return notFound("page not found")
	}
	raw, action := rest[:i], rest[i+1:]
	switch r.Method + " " + action {
	case "GET json":
		return d.inspectImage(w, r, raw)
	case "GET history":
		return d.imageHistory(w, r, raw)
	case "GET get":
		return d.saveRequest(w, r, []string{raw})
	case "POST tag":
		return d.tagImage(w, r, raw)
	case "POST push":
		return d.pushRequest(w, r, raw)
	}
	return notFound("page not found")
}
