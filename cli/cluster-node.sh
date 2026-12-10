#!/bin/bash
set -euo pipefail
. /run/kw-lower/timmy-node-env
umount -l /oldroot
mount --make-rshared /
hostname "$NODE_NAME"
echo "$NODE_NAME" >/etc/hostname
printf '127.0.0.1 localhost\n%s %s\n' "$NODE_IP" "$NODE_NAME" >/etc/hosts
sysctl -w net.ipv4.ip_forward=1 net.bridge.bridge-nf-call-iptables=1
update-alternatives --set iptables /usr/sbin/iptables-nft
update-alternatives --set ip6tables /usr/sbin/ip6tables-nft
# The KIND image normally runs inside Docker. On a whole guest, runc uses
# its usual OCI spec and the kubelet uses the guest's own cgroup hierarchy.
sed -i '/base_runtime_spec =/d' /etc/containerd/config.toml
# The host's mirrors of whole registries, for the images of pods.
if [ -f /run/kw-lower/timmy-registries ]; then
    . /run/kw-lower/timmy-registries
    printf '\n[plugins."io.containerd.grpc.v1.cri".registry]\n  config_path = "/etc/containerd/certs.d"\n' >>/etc/containerd/config.toml
fi
rm -f /etc/systemd/system/kubelet.service.d/11-kind.conf
cat >/etc/systemd/system/timmy-bootstrap.service <<'EOF'
[Unit]
After=containerd.service
Requires=containerd.service
OnFailure=poweroff.target
[Service]
Type=oneshot
ExecStart=/bin/bash /run/kw-lower/timmy-bootstrap
StandardOutput=journal+console
StandardError=journal+console
EOF
ln -s /etc/systemd/system/timmy-bootstrap.service /etc/systemd/system/multi-user.target.wants/timmy-bootstrap.service
exec /sbin/init
