{
  description = "Avi development environment";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { nixpkgs, ... }:
    let
      forEachSystem = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ];
    in {
      devShells = forEachSystem (system:
        let pkgs = nixpkgs.legacyPackages.${system};
        in {
          default = pkgs.mkShell {
            packages = [ pkgs.go pkgs.git pkgs.gnumake pkgs.bubblewrap pkgs.socat pkgs.opentofu ];
            GOTOOLCHAIN = "local";
          };
        });
      packages = forEachSystem (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          guest = nixpkgs.lib.nixosSystem {
            inherit system;
            modules = [
              ./vm-guest.nix
              {
                nix.registry.nixpkgs.to = {
                  type = "github";
                  owner = "NixOS";
                  repo = "nixpkgs";
                  inherit (nixpkgs) rev;
                };
              }
            ];
          };
        in {
          avi-vm = import ./vm-launcher.nix {
            inherit pkgs;
            inherit (guest) config;
          };
        });
    };
}
