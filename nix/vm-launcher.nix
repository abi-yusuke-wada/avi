{ pkgs, config }:

let
  guestSystem = config.system.build.toplevel;
  guestClosure = pkgs.closureInfo { rootPaths = [ guestSystem ]; };
  # Direct kernel boot needs neither an installed bootloader nor KVM when
  # constructing the cached base image. Every job writes to a separate overlay.
  guestDisk = pkgs.runCommand "avi-guest-disk" {
    nativeBuildInputs = [ config.system.build.nixos-install pkgs.e2fsprogs pkgs.lkl pkgs.nix pkgs.qemu-utils ];
  } ''
    root="$TMPDIR/root"
    mkdir -p "$root" "$out"
    export NIX_STATE_DIR="$TMPDIR/state"
    nix-store --load-db < ${guestClosure}/registration
    # nixos-install opens a local store below the build directory.
    chmod 755 "$TMPDIR"
    nixos-install --root "$root" --system ${guestSystem} \
      --no-bootloader --no-root-passwd --no-channel-copy --substituters ""

    truncate -s 16G guest.raw
    mkfs.ext4 -q -F -L avi-root guest.raw
    cptofs -p -t ext4 -i guest.raw "$root"/* /
    qemu-img convert -f raw -O qcow2 guest.raw "$out/nixos.qcow2"
  '';
  isArm = pkgs.stdenv.hostPlatform.isAarch64;
  target = if isArm then "aarch64" else "x86_64";
  machine = if isArm then "virt" else "q35";
  console = if isArm then "ttyAMA0" else "ttyS0";
  qemu = pkgs.qemu_kvm;
in pkgs.writeShellApplication {
  name = "avi-vm";
  runtimeInputs = [ pkgs.coreutils pkgs.gnutar ];
  text = ''
    if [[ $# != 4 || $1 != --socket || $3 != --worker || $2 != */worker.sock ]]; then
      printf 'Usage: avi-vm --socket DIRECTORY/worker.sock --worker AVI_EXECUTABLE\n' >&2
      exit 2
    fi
    socket=$2
    worker=$4
    cd -- "$(dirname -- "$socket")"
    umask 077
    install -m 0555 -- "$worker" avi
    tar -cf worker.tar avi
    ${qemu}/bin/qemu-img create -f qcow2 -F qcow2 -b ${guestDisk}/nixos.qcow2 guest.qcow2

    exec ${qemu}/bin/qemu-system-${target} \
      -name avi-guest -machine ${machine},accel=kvm:tcg -cpu max -smp 2 -m 2048 \
      -trace enable=kvm_init_vcpu \
      -nodefaults -no-reboot -display none -monitor none -serial stdio \
      -kernel ${guestSystem}/kernel -initrd ${guestSystem}/initrd \
      -append "$(cat ${guestSystem}/kernel-params) init=${guestSystem}/init console=${console}" \
      -drive if=none,id=guest,file=guest.qcow2,format=qcow2 \
      -device virtio-blk-pci,drive=guest \
      -drive if=none,id=worker,file=worker.tar,format=raw,readonly=on \
      -device virtio-blk-pci,drive=worker,serial=avi-worker \
      -device virtio-rng-pci \
      -device virtio-serial-pci \
      -chardev socket,id=avi-worker,path=worker.sock,server=on,wait=off \
      -device virtserialport,chardev=avi-worker,name=org.avi.worker \
      -netdev 'user,id=avi-net,restrict=on,ipv6=off,guestfwd=tcp:10.0.2.100:3128-cmd:${pkgs.socat}/bin/socat - UNIX-CONNECT:proxy.sock' \
      -device virtio-net-pci,netdev=avi-net
  '';
}
