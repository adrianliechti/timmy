package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/gofrs/flock"
	"github.com/spf13/pflag"
)

const clusterUsage = `Usage: %s cluster [OPTIONS]

Run a single-node Kubernetes cluster until Ctrl-C. Its kubeconfig context is
selected while it runs. Each run starts an empty cluster: its workloads,
volumes and certificates go when it stops.

Options:
`

// nodeImage is the KIND node image of Kubernetes v1.35.5, pinned by the
// digest of its multi-platform index. A mirror of docker.io serves it too.
const nodeImage = "docker.io/kindest/node@sha256:ce977ae6d65918d0b58a5f8b5e940429c2ce42fa3a5619ec2bbc60b949c0ac95"

type clusterOptions struct {
	name, kubeconfig, cni string
	size                  guestSize
	port                  uint16
}

var kubeNodeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func (cmd Command) cluster(ctx context.Context, args []string) error {
	o, err := parseCluster(args, cmd.Stdout, cmd.Name)
	if errors.Is(err, pflag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	return cmd.runCluster(ctx, o)
}

func parseCluster(args []string, out io.Writer, name string) (clusterOptions, error) {
	var o clusterOptions
	var size sizeFlags
	f := pflag.NewFlagSet("cluster", pflag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&o.name, "name", "cluster-dev", "Kubernetes node and context name")
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "Kubeconfig to select the cluster in (default KUBECONFIG or ~/.kube/config)")
	f.StringVar(&o.cni, "cni", "", "Pod network manifest, or NONE to skip installation (default KIND networking)")
	f.Uint16Var(&o.port, "api-port", 0, "Kubernetes API port on 127.0.0.1 (default an available port)")
	size.add(f, "CPUs for the node (default 2)", "Memory for the node (default 4g)")
	f.Usage = func() {
		fmt.Fprintf(out, clusterUsage, name)
		f.PrintDefaults()
	}
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 {
		return o, fmt.Errorf("cluster takes no arguments, got %q", f.Arg(0))
	}
	if len(o.name) > 63 || !kubeNodeName.MatchString(o.name) {
		return o, fmt.Errorf("invalid --name %q, use a lowercase DNS label of up to 63 characters", o.name)
	}
	var err error
	if o.size, err = size.get(); err != nil {
		return o, err
	}
	o.size = o.size.or(guestSize{cpus: 2, memory: 4 << 30})
	if o.size.memory < 2<<30 {
		return o, errors.New("cluster needs at least 2 GiB of memory for the control plane")
	}
	return o, nil
}

func (cmd Command) runCluster(ctx context.Context, o clusterOptions) (result error) {
	var manifest []byte
	var err error
	if o.cni != "" && !strings.EqualFold(o.cni, "NONE") {
		if manifest, err = os.ReadFile(o.cni); err != nil {
			return fmt.Errorf("read CNI manifest: %w", err)
		}
	}
	mirrors, err := loadMirrors()
	if err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	clusters := filepath.Join(state, "clusters")
	if err = os.MkdirAll(clusters, 0700); err != nil {
		return err
	}
	// One run of a name at a time. The files of a run that did not stop
	// cleanly stay until the next run of its name.
	lock := flock.New(filepath.Join(clusters, o.name+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("cluster %s is already running", o.name)
	}
	defer lock.Close()
	dir := filepath.Join(clusters, o.name)
	if err = os.RemoveAll(dir); err != nil {
		return err
	}
	paths, err := kubeconfigPaths(o.kubeconfig)
	if err != nil {
		return err
	}
	if _, _, err := availableKubeContext(paths, o.name); err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, fmt.Errorf("remove cluster files in %s: %w", dir, err))
		}
	}()
	link, err := roomette.NewNetwork(ctx)
	if err != nil {
		return err
	}
	defer link.Close()
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(o.port)))
	if o.port == 0 {
		if address, err = freeAddress("tcp", "127.0.0.1"); err != nil {
			return err
		}
	}
	if err = link.Publish("tcp", address, 6443); err != nil {
		return fmt.Errorf("publish Kubernetes API at %s: %w", address, err)
	}
	fmt.Fprintf(cmd.Stderr, "Starting Kubernetes node %s…\n", o.name)
	return cmd.runClusterNode(ctx, state, dir, link, o, manifest, mirrors, func(creds clusterCredentials) (func() error, error) {
		restore, err := selectKubeContext(ctx, paths, o.name, "https://"+address, creds)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(cmd.Stderr, "Kubernetes %s at https://%s\nSelected context %s in %s\nPress Ctrl-C to stop the cluster.\n",
			creds.Version, address, o.name, paths[0])
		return restore, nil
	})
}
