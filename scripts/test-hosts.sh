#!/bin/bash
# Two disposable Linux guests, one private point-to-point Ethernet segment.
# QEMU_ROOT may point at locally extracted Debian packages.
set -euo pipefail
umask 077
unset ATOMOS_OWNER_IP ATOMOS_PEER_IP
cd "$(dirname "$0")/.."
root=${QEMU_ROOT:-}
dir=$(mktemp -d)
dir=$(cd "$dir" && pwd)
owner=
peer=
cleanup() {
  for pid in "$owner" "$peer"; do
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; fi
  done
  rm -rf "$dir"
}
trap cleanup EXIT
: "${GUEST_KERNEL:?set GUEST_KERNEL to a Debian cloud-amd64 vmlinuz path}"
modules=${GUEST_MODULES:-"$root/usr/lib/modules/${GUEST_KERNEL##*/vmlinuz-}"}
CGO_ENABLED=0 go test -c -tags 'integration release rc2' -o "$dir/test" .
ATOMOS_GUEST_ROOT="$dir" "$dir/test" -test.run '^TestRC2IssueHostCredentials$'
for role in owner peer; do
  (
    cd "$dir/$role"
    mkdir proc sys dev tmp
    cp "$root/usr/bin/busybox" busybox
    cp "$dir/test" test
    for driver in failover net_failover virtio_net; do
      f=$(find "$modules" -name "$driver.ko.xz" -print -quit)
      xz -dc "$f" > "$driver.ko"
    done
    cat > init <<'INIT'
#!/busybox sh
set -e
/busybox mount -t proc proc /proc
/busybox mount -t sysfs sys /sys
/busybox mount -t devtmpfs dev /dev
for module in failover net_failover virtio_net; do /busybox insmod "/$module.ko"; done
/busybox ip link set lo up
/busybox ip link set eth0 up
/busybox ip addr add "$VMIP/24" dev eth0
if /test -test.run '^TestRC2VirtualHost$' -test.v -test.timeout=200s; then echo GUEST_PASS; else echo GUEST_FAILED; fi
/busybox poweroff -f
INIT
    chmod 700 init
    find . -print0 | "$root/usr/bin/cpio" --null --quiet -o -H newc > "$dir/$role.img"
  )
done
boot() {
  local role=$1 number=$2 server=$3
  LD_LIBRARY_PATH="$root/usr/lib/x86_64-linux-gnu${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" \
    timeout 260s "$root/usr/bin/qemu-system-x86_64" -accel tcg -nodefaults -display none -serial stdio \
    -no-reboot -m 768M -smp 2 -cpu max -kernel "$GUEST_KERNEL" -initrd "$dir/$role.img" \
    -bios "$root/usr/share/seabios/bios-256k.bin" -L "$root/usr/share/qemu" \
    -append "console=ttyS0 quiet panic=1 random.trust_cpu=on ATOMOS_GUEST=$role VMIP=10.44.0.$number" \
    -netdev "stream,id=net,server=$server,addr.type=unix,addr.path=$dir/cable" \
    -device "virtio-net-pci,netdev=net,mac=52:54:00:12:34:0$number,romfile=" \
    -object rng-random,filename=/dev/urandom,id=rng -device virtio-rng-pci,rng=rng \
    > "$dir/$role.log" 2>&1 &
  pid=$!
}
boot owner 1 on
owner=$pid
for i in {1..100}; do
  [[ -S "$dir/cable" ]] && break
  kill -0 "$owner" 2>/dev/null || { cat "$dir/owner.log"; exit 1; }
  sleep .1
done
boot peer 2 off
peer=$pid
result=0
wait "$owner" || result=1
owner=
if ! grep -q '^GUEST_PASS' "$dir/owner.log"; then kill "$peer" 2>/dev/null || true; fi
wait "$peer" || result=1
peer=
for role in owner peer; do
  if grep -q '^GUEST_PASS' "$dir/$role.log" && grep -q "host=$role " "$dir/$role.log"; then
    grep "host=$role " "$dir/$role.log"
  else
    tail -30 "$dir/$role.log" >&2
    result=1
  fi
done
exit "$result"
