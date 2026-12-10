#!/bin/bash
set -euo pipefail
. /run/kw-lower/timmy-node-env
export KUBECONFIG=/etc/kubernetes/admin.conf
version=$(cat /kind/version)
cat >/run/timmy-kubeadm.yaml <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint:
  advertiseAddress: "$NODE_IP"
nodeRegistration:
  name: "$NODE_NAME"
  criSocket: unix:///run/containerd/containerd.sock
  imagePullPolicy: Never
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: "$version"
networking:
  podSubnet: 10.244.0.0/16
apiServer:
  certSANs: ["127.0.0.1"]
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
cgroupDriver: systemd
failSwapOn: false
EOF
# A development control plane can also run with a single CPU.
kubeadm init --config=/run/timmy-kubeadm.yaml --ignore-preflight-errors=NumCPU --skip-token-print
kubectl taint node "$NODE_NAME" node-role.kubernetes.io/control-plane-
# KIND's local-path provisioner is the default StorageClass, so that
# PersistentVolumeClaims bind. Its images are in the node image.
kubectl apply -f /kind/manifests/default-storage.yaml
if [ "$CNI" != NONE ]; then
    if [ "$CNI" = default ]; then
        sed 's|{{ .PodSubnet }}|10.244.0.0/16|g' /kind/manifests/default-cni.yaml >/run/timmy-cni.yaml
    else
        cp /run/kw-lower/timmy-cni /run/timmy-cni.yaml
    fi
    kubectl apply -f /run/timmy-cni.yaml
    kubectl wait --for=condition=Ready "node/$NODE_NAME" --timeout=4m
fi
kubectl config view --raw --minify -o json |
    jq -ce --arg version "$version" '{version: $version, ca: .clusters[0].cluster["certificate-authority-data"], cert: .users[0].user["client-certificate-data"], key: .users[0].user["client-key-data"]}' |
    /run/kw-lower/kw/layer/usr/bin/kwbox vsock open "3=$READY_PORT" -- /bin/sh -c 'cat >&3'
