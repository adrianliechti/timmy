package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/distribution/reference"
	"github.com/spf13/pflag"
)

const clusterUsage = `Usage: %[1]s COMMAND

Commands:
  run      Run a single-node Kubernetes cluster in the foreground

Use '%[1]s run --help' for options.`

const (
	defaultNodeRepository = "docker.io/kindest/node"
	nodeImageVersion      = "v1.35.5@sha256:ce977ae6d65918d0b58a5f8b5e940429c2ce42fa3a5619ec2bbc60b949c0ac95"
)

type clusterOptions struct {
	name, image, kubeconfig, cni string
	size                         guestSize
	port                         uint16
}

var kubeNodeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func (cmd Command) clusterCommand(ctx context.Context, args []string) error {
	cmd.Name += " cluster"
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintf(cmd.Stdout, clusterUsage+"\n", cmd.Name)
		return nil
	}
	if args[0] != "run" {
		return fmt.Errorf("unknown cluster command %q\n%s", args[0], fmt.Sprintf(clusterUsage, cmd.Name))
	}
	o, err := parseClusterRun(args[1:], cmd.Stdout, cmd.Name)
	if errors.Is(err, pflag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	return cmd.runCluster(ctx, o)
}

func parseClusterRun(args []string, out io.Writer, name string) (clusterOptions, error) {
	var o clusterOptions
	var size sizeFlags
	f := pflag.NewFlagSet("run", pflag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&o.name, "name", "cluster-dev", "Kubernetes node and context name")
	repository := f.String("node-repository", cmp.Or(os.Getenv("TIMMY_CLUSTER_NODE_REPOSITORY"), defaultNodeRepository), "Repository for the pinned KIND node image (TIMMY_CLUSTER_NODE_REPOSITORY)")
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "Kubeconfig to select the cluster in (default KUBECONFIG or ~/.kube/config)")
	f.StringVar(&o.cni, "cni", "", "Pod network manifest, or NONE to skip installation (default KIND networking)")
	f.Uint16Var(&o.port, "api-port", 0, "Kubernetes API port on 127.0.0.1 (default an available port)")
	size.add(f, "CPUs for the node (default 2)", "Memory for the node (default 4g)")
	f.Usage = func() {
		fmt.Fprintf(out, "Usage: %s run [OPTIONS]\n\nRun Kubernetes until Ctrl-C. Its kubeconfig context is selected while it runs.\n\n", name)
		f.PrintDefaults()
	}
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 {
		return o, fmt.Errorf("cluster run takes no positional arguments, got %q", f.Arg(0))
	}
	if len(o.name) > 63 || !kubeNodeName.MatchString(o.name) {
		return o, fmt.Errorf("invalid --name %q, use a lowercase DNS label of up to 63 characters", o.name)
	}
	ref, err := reference.ParseNormalizedNamed(*repository)
	if err != nil || !reference.IsNameOnly(ref) {
		return o, fmt.Errorf("invalid node repository %q, expected a repository without a tag or digest", *repository)
	}
	o.image, err = localReference(ref.Name() + ":" + nodeImageVersion)
	if err != nil {
		return o, err
	}
	if o.size, err = size.get(); err != nil {
		return o, err
	}
	o.size = o.size.or(guestSize{cpus: 2, memory: 4 << 30})
	if o.size.memory < 2<<30 {
		return o, errors.New("cluster run needs at least 2 GiB of memory for the control plane")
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
	paths, err := kubeconfigPaths(o.kubeconfig)
	if err != nil {
		return err
	}
	if _, _, err := availableKubeContext(paths, o.name); err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(state, ".cluster-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			result = fmt.Errorf("remove cluster files in %s: %w", dir, err)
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
	return cmd.runClusterNode(ctx, state, dir, link, o, manifest, func(creds clusterCredentials) (func() error, error) {
		restore, err := selectKubeContext(ctx, paths, o.name, "https://"+address, creds)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(cmd.Stderr, "Kubernetes %s at https://%s\nSelected context %s in %s\nPress Ctrl-C to stop the cluster.\n",
			creds.Version, address, o.name, paths[0])
		return restore, nil
	})
}
