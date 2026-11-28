{
  description = "Avi development environment";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { nixpkgs, ... }: {
    devShells = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (system:
      let pkgs = nixpkgs.legacyPackages.${system};
      in {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.git pkgs.gnumake pkgs.bubblewrap pkgs.socat ];
          GOTOOLCHAIN = "local";
        };
      });
  };
}
