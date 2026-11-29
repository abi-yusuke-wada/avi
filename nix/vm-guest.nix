{ config, pkgs, ... }:

let
  proxy = "http://10.0.2.100:3128";
  inputDisk = "/dev/disk/by-id/virtio-avi-worker";
  workerPort = "/dev/virtio-ports/org.avi.worker";
  workerDevices = [
    "dev-disk-by\\x2did-virtio\\x2davi\\x2dworker.device"
    "dev-virtio\\x2dports-org.avi.worker.device"
  ];
  unpackWorker = pkgs.writeShellScript "avi-unpack-worker" ''
    set -eu
    ${pkgs.gnutar}/bin/tar -xf ${inputDisk} -C /run/avi-worker avi
    ${pkgs.coreutils}/bin/chmod 0555 /run/avi-worker/avi
  '';
in {
  system.stateVersion = "26.05";
  networking.hostName = "avi-guest";
  networking.useDHCP = true;
  boot.loader.grub.enable = false;
  boot.initrd.availableKernelModules = [ "virtio_pci" "virtio_blk" ];
  boot.kernelModules = [ "virtio_console" "virtio_net" ];

  fileSystems."/" = {
    device = "/dev/disk/by-label/avi-root";
    fsType = "ext4";
  };

  security.sudo.enable = false;
  # There is no interactive login on this disposable guest.
  users.allowNoPasswordLogin = true;
  users.mutableUsers = false;
  users.groups.avi = {};
  users.users.avi = {
    isNormalUser = true;
    group = "avi";
  };
  services.openssh.enable = false;

  environment.systemPackages = [ pkgs.bash pkgs.gitMinimal ];
  nix.channel.enable = false;
  nix.settings.experimental-features = [ "nix-command" "flakes" ];
  systemd.services.nix-daemon.environment.https_proxy = proxy;

  services.udev.extraRules = ''
    SUBSYSTEM=="virtio-ports", ATTR{name}=="org.avi.worker", GROUP="avi", MODE="0660", TAG+="systemd", ENV{SYSTEMD_ALIAS}="${workerPort}"
  '';

  systemd.services.avi-worker = {
    description = "Avi workspace worker";
    wantedBy = [ "multi-user.target" ];
    requires = workerDevices;
    after = workerDevices;
    path = [ pkgs.bash pkgs.coreutils pkgs.gitMinimal config.nix.package ];
    environment = {
      https_proxy = proxy;
      NIX_SSL_CERT_FILE = "/etc/ssl/certs/ca-certificates.crt";
      SSL_CERT_FILE = "/etc/ssl/certs/ca-certificates.crt";
    };
    serviceConfig = {
      User = "avi";
      Group = "avi";
      WorkingDirectory = "/home/avi";
      UMask = "0077";
      NoNewPrivileges = true;
      StandardOutput = "journal+console";
      StandardError = "journal+console";
      RuntimeDirectory = "avi-worker";
      RuntimeDirectoryMode = "0700";
      ExecStartPre = "+${unpackWorker}";
      ExecStart = "/run/avi-worker/avi vm-worker ${workerPort}";
    };
  };
}
