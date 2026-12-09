package cli

import (
	"archive/tar"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// testAuthority is a certificate authority, its certificate as PEM, and a
// certificate for timmy.test that it issued, as PEM.
func testAuthority(t *testing.T, commonName string) (*x509.Certificate, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: commonName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "timmy.test"}, DNSNames: []string{"timmy.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
}

// layerFiles is the regular files of an image's layers, by layer.
func layerFiles(t *testing.T, image v1.Image) []map[string][]byte {
	t.Helper()
	layers, err := image.Layers()
	if err != nil {
		t.Fatal(err)
	}
	var all []map[string][]byte
	for _, layer := range layers {
		rc, err := layer.Uncompressed()
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{}
		r := tar.NewReader(rc)
		for {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Typeflag == tar.TypeReg {
				data, err := io.ReadAll(r)
				if err != nil {
					t.Fatal(err)
				}
				files[strings.TrimPrefix(h.Name, "./")] = data
			}
		}
		rc.Close()
		all = append(all, files)
	}
	return all
}

// RUN steps trust the host's certificate authorities, and the image has
// none of them.
func TestGuestBuildCertificates(t *testing.T) {
	if os.Getenv("TIMMY_TEST_GUEST") != "1" {
		t.Skip("set TIMMY_TEST_GUEST=1 to boot Roomette")
	}
	testRegistry(t)
	if os.Getenv("TIMMY_HOME") == "" {
		t.Setenv("TIMMY_HOME", t.TempDir())
	}
	host, hostPEM, leafPEM := testAuthority(t, "timmy test: the host's authority")
	_, imagePEM, _ := testAuthority(t, "timmy test: the image's authority")
	orig := hostCertificates
	hostCertificates = func() ([]*x509.Certificate, error) { return []*x509.Certificate{host}, nil }
	t.Cleanup(func() { hostCertificates = orig })

	dir := t.TempDir()
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", filepath.Join(dir, "probe-"+arch), filepath.Join("testdata", "cert-probe.go"))
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s probe: %s (%v)", arch, output, err)
		}
	}
	for name, data := range map[string][]byte{"leaf.pem": leafPEM, "image.crt": imagePEM} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const base = `FROM scratch
ARG TARGETARCH
COPY --chmod=0755 probe-${TARGETARCH} /probe
COPY leaf.pem /leaf.pem
COPY image.crt /etc/ssl/certs/ca-certificates.crt
`
	// The layers: the probe, the leaf, the bundle, then a step each. A
	// command may name the variable for Node.js, and the image's own
	// variable wins.
	dockerfile := base + `RUN ["/probe", "touch", "/etc/ssl/certs/ca-certificates.crt"]
RUN ["/probe", "verify", "/leaf.pem", "/trusted", "say \"NODE_EXTRA_CA_CERTS=\""]
RUN ["/probe", "copy", "/etc/ssl/certs/ca-certificates.crt", "/copied/ca-certificates.crt"]
RUN ["/probe", "rewrite", "/etc/ssl/certs/ca-certificates.crt"]
ENV NODE_EXTRA_CA_CERTS=/image.crt
RUN ["/probe", "verify", "/leaf.pem", "/trusted-too"]
`
	build := func(tag, dockerfile string, args ...string) []v1.Image {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0600); err != nil {
			t.Fatal(err)
		}
		args = append([]string{"build", "--platform", "linux/amd64,linux/arm64", "--push", "-t", tag}, append(args, dir)...)
		if err := (Command{}).Run(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		ref, err := name.ParseReference(tag)
		if err != nil {
			t.Fatal(err)
		}
		index, err := remote.Index(ref, remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := index.IndexManifest()
		if err != nil {
			t.Fatal(err)
		}
		var images []v1.Image
		for _, d := range manifest.Manifests {
			image, err := index.Image(d.Digest)
			if err != nil {
				t.Fatal(err)
			}
			images = append(images, image)
		}
		if len(images) != 2 {
			t.Fatalf("%d images, want 2", len(images))
		}
		return images
	}
	hostLine := []byte(strings.Split(string(hostPEM), "\n")[1])
	const bundle = "etc/ssl/certs/ca-certificates.crt"
	for _, image := range build("registry.example.test/certificates:host", dockerfile) {
		cfg, err := image.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		arch := cfg.Architecture
		layers := layerFiles(t, image)
		if len(layers) != 8 {
			t.Fatalf("%s: %d layers, want 8", arch, len(layers))
		}
		for i, files := range layers {
			for name, data := range files {
				if bytes.Contains(data, hostLine) || bytes.Contains(data, []byte("timmy: the")) {
					t.Errorf("%s: layer %d has the host's authority in %s", arch, i, name)
				}
			}
		}
		if got := string(layers[3][bundle]); got != string(imagePEM) {
			t.Errorf("%s: the bundle after a step that set its time: %q", arch, got)
		}
		verify := layers[4]
		if got := string(verify["trusted"]); got != "trusted\n/etc/ssl/certs/ca-certificates.crt\n" {
			t.Errorf("%s: the step's trust: %q", arch, got)
		}
		if _, ok := verify[bundle]; ok || len(verify) != 1 {
			t.Errorf("%s: the files of a step that left the bundle alone: %v", arch, keys(verify))
		}
		if got := string(layers[5]["copied/ca-certificates.crt"]); got != string(imagePEM) {
			t.Errorf("%s: the step's copy of the bundle: %q", arch, got)
		}
		if got := string(layers[6][bundle]); got != string(imagePEM) {
			t.Errorf("%s: the bundle that a step wrote anew: %q", arch, got)
		}
		if got := string(layers[7]["trusted-too"]); got != "trusted\n/image.crt\n" {
			t.Errorf("%s: the trust of a step whose image sets NODE_EXTRA_CA_CERTS: %q", arch, got)
		}
	}
	// Without the host's authorities, a step has the image's alone.
	for _, image := range build("registry.example.test/certificates:image", base+`RUN ["/probe", "verify", "/leaf.pem", "/trusted"]
`, "--no-host-certificates", "--no-cache") {
		layers := layerFiles(t, image)
		if got := string(layers[len(layers)-1]["trusted"]); got != "untrusted\n\n" {
			t.Errorf("--no-host-certificates: the step's trust: %q", got)
		}
	}
}

func keys(m map[string][]byte) []string {
	var l []string
	for k := range m {
		l = append(l, k)
	}
	return l
}
