#!/bin/sh
# Boot a throwaway Linux VM with a real cgroup v2 hierarchy, run a script in it
# as root, and copy its /results back.
#
#   scripts/vm.sh GUEST_SCRIPT OUTPUT_DIR
#
# Needs qemu-system-x86, a static busybox, cpio and a kernel image (Ubuntu:
# qemu-system-x86 busybox-static cpio linux-image-virtual). No KVM needed, but
# without it the guest is emulated and slow.
set -eu
guest=$(realpath "$1")
mkdir -p "$2"
outdir=$(realpath "$2")
cd "$(dirname "$0")/.."

KERNEL=${KERNEL:-$(ls /boot/vmlinuz-* | sort -V | tail -1)}
BUSYBOX=${BUSYBOX:-/bin/busybox}
SMP=${SMP:-4}
MEM=${MEM:-3072}
ACCEL=tcg,thread=multi
[ -w /dev/kvm ] && ACCEL=kvm
sh scripts/build.sh

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/initrd/bin" "$work/initrd/opt"
cp "$BUSYBOX" "$work/initrd/bin/busybox"
cp build/podruntime build/modelserver build/loadgen build/probe build/integration.test build/podruntime-nofloors "$work/initrd/opt/"
cp "$guest" "$work/initrd/opt/guest.sh"

# pivot_root(2) fails while / is the initramfs, so move to a tmpfs first.
cat > "$work/initrd/init" <<'INIT'
#!/bin/busybox sh
/bin/busybox mkdir -p /newroot
/bin/busybox mount -t tmpfs -o size=80% tmpfs /newroot
/bin/busybox cp -a /bin /opt /newroot/
for d in proc sys dev tmp etc root disk results; do /bin/busybox mkdir -p "/newroot/$d"; done
/bin/busybox mount -t devtmpfs dev /newroot/dev
exec /bin/busybox switch_root /newroot /bin/busybox sh /opt/init2.sh
INIT
cat > "$work/initrd/opt/init2.sh" <<'INIT'
/bin/busybox --install -s /bin
export PATH=/bin
mount -t proc proc /proc
mount -t sysfs sys /sys
mount -t cgroup2 cgroup2 /sys/fs/cgroup
mount -t tmpfs tmpfs /tmp
ip link set lo up
[ -b /dev/vda ] && mount /dev/vda /disk
cd /tmp
sh /opt/guest.sh
status=$?
echo "=== RESULTS"
tar -C /results -cz . | base64
echo "=== END RESULTS"
echo "=== GUEST EXIT $status"
sync
poweroff -f
INIT
chmod +x "$work/initrd/init"
(cd "$work/initrd" && find . | cpio -o -H newc --quiet | gzip -1) > "$work/initrd.gz"

echo "booting $(basename "$KERNEL"), $SMP CPUs, $MEM MB, accel=$ACCEL"
timeout "${VM_TIMEOUT:-900}" qemu-system-x86_64 -accel "$ACCEL" -smp "$SMP" -m "$MEM" \
	-kernel "$KERNEL" -initrd "$work/initrd.gz" -append "console=ttyS0 quiet loglevel=1 panic=-1" \
	-display none -monitor none -serial stdio -no-reboot \
	${DISK:+-drive file=$DISK,format=raw,if=virtio} < /dev/null | tr -d '\r' > "$work/console.log" || true

sed -n '/^=== RESULTS$/,/^=== END RESULTS$/p' "$work/console.log" | sed '1d;$d' | base64 -d | tar -xz -C "$outdir"
sed '/^=== RESULTS$/,/^=== END RESULTS$/d' "$work/console.log"
grep -qx "=== GUEST EXIT 0" "$work/console.log"
