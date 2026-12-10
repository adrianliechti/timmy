package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
)

//go:embed cluster-init.sh
var clusterInit []byte

//go:embed cluster-node.sh
var clusterNodeInit []byte

//go:embed cluster-bootstrap.sh
var clusterBootstrap []byte

type clusterCredentials struct {
	Version string `json:"version"`
	CA      string `json:"ca"`
	Cert    string `json:"cert"`
	Key     string `json:"key"`
}

// runClusterNode boots a private copy of the KIND node disk and delivers
// its client certificate once kubeadm and the network are ready.
func (cmd Command) runClusterNode(ctx context.Context, state, dir string, network *roomette.Network, o clusterOptions, manifest []byte, mirrors registryMirrors, ready func(clusterCredentials) (func() error, error)) error {
	img, err := cmd.resolveRunImage(ctx, state, runOptions{image: nodeImage, platform: hostPlatform()})
	if err != nil {
		return fmt.Errorf("resolve node image %s: %w", nodeImage, err)
	}
	path, _, err := cmd.rootfsDisk(ctx, state, img, dir)
	if err != nil {
		return err
	}
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil {
		return err
	}
	root, closeRoot, err := rootfsOverlay(path, filepath.Join(dir, "node.delta"), false)
	if err != nil {
		return err
	}
	defer closeRoot()
	disks = append(disks, root)
	sockets := vsock.New()
	defer sockets.Close()
	ln, err := sockets.Listen(0)
	if err != nil {
		return err
	}
	defer ln.Close()
	files := initFiles()
	files["kw/layer/usr/local/sbin/kw-init"] = clusterInit
	files["timmy-node-init"] = clusterNodeInit
	files["timmy-bootstrap"] = clusterBootstrap
	// The pods pull through the mirrors of whole registries as well.
	if registries := mirrors.containerdRegistries(); len(registries) != 0 {
		files["timmy-registries"] = registries
	}
	cni := "default"
	if strings.EqualFold(o.cni, "NONE") {
		cni = "NONE"
	} else if o.cni != "" {
		cni = "custom"
		files["timmy-cni"] = manifest
	}
	files["timmy-node-env"] = fmt.Appendf(nil, "NODE_NAME=%s\nNODE_IP=%s\nREADY_PORT=%d\nCNI=%s\n",
		shQuote(o.name), shQuote(network.IP()), ln.Port(), cni)
	log, err := os.Create(filepath.Join(dir, "node.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	guestCtx, stop := context.WithCancelCause(ctx)
	done := make(chan struct{})
	var guestErr error
	go func() {
		guestErr = roomette.Run(guestCtx, roomette.Config{Kernel: kernel, Console: log, Disks: disks, Network: network, Sockets: sockets,
			InitFiles: files, CPUs: o.size.cpus, Memory: o.size.memory})
		sockets.Close() // Release Accept or Read even if the guest failed before bootstrap.
		close(done)
	}()
	defer func() { stop(nil); <-done }()
	timer := time.AfterFunc(10*time.Minute, func() { stop(errors.New("timed out bootstrapping Kubernetes")) })
	defer timer.Stop()
	var creds clusterCredentials
	conn, err := ln.Accept()
	if err == nil {
		err = json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&creds)
		conn.Close()
	}
	timer.Stop()
	if err != nil {
		stop(fmt.Errorf("read cluster readiness: %w", err))
		<-done
		// Include kubeadm's diagnostic before the temporary disk and log go away.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if size, e := log.Seek(0, io.SeekEnd); e == nil {
			io.Copy(cmd.Stderr, io.NewSectionReader(log, max(0, size-4096), 4096))
		}
		return errors.Join(context.Cause(guestCtx), guestErr)
	}
	if creds.CA == "" || creds.Cert == "" || creds.Key == "" {
		return errors.New("node returned incomplete Kubernetes credentials")
	}
	restore, err := ready(creds)
	if err != nil {
		return err
	}
	<-done
	if err := restore(); err != nil {
		return fmt.Errorf("restore kubeconfig: %w", err)
	}
	if cause := context.Cause(guestCtx); cause != nil {
		return cause
	}
	return errors.Join(errors.New("Kubernetes node stopped"), guestErr)
}
