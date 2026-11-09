{
  description = "Arabica development and packaging flake";
  inputs = {
    nixpkgs.url = "nixpkgs/nixpkgs-unstable";
  };
  outputs =
    { nixpkgs, self, ... }:
    let
      forAllSystems =
        function:
        nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (
          system: function nixpkgs.legacyPackages.${system} system
        );
    in
    {
      devShells = forAllSystems (
        pkgs: system: {
          default = pkgs.mkShell {
            packages = with pkgs; [
              go_1_27
              just
              nodejs
              pnpm
              prettier
            ];
          };
        }
      );
      packages = forAllSystems (
        pkgs: system: rec {
          arabica = pkgs.callPackage ./nix/default.nix { appName = "arabica"; };
          default = arabica;
          tab = pkgs.callPackage ./nix/tab-package.nix { };
          arabica-index = pkgs.callPackage ./nix/record-index-package.nix { };
          container = pkgs.callPackage ./nix/container.nix { inherit arabica; };
        }
      );
      checks = forAllSystems (
        pkgs: system: {
          tab-module = import ./nix/tab-module-test.nix { inherit pkgs; };
          record-index-module = import ./nix/record-index-module-test.nix { inherit pkgs; };
          arabica-index = self.packages.${system}.arabica-index;
          record-index-smoke = import ./nix/record-index-smoke-test.nix {
            inherit pkgs;
            inherit (self.packages.${system}) arabica-index;
          };
          tab-smoke = import ./nix/tab-smoke-test.nix {
            inherit pkgs;
            tab = self.packages.${system}.tab;
          };
        }
      );
      apps = forAllSystems (
        pkgs: system: {
          default = {
            type = "app";
            program = "${self.packages.${system}.arabica}/bin/arabica";
          };
          arabica = {
            type = "app";
            program = "${self.packages.${system}.arabica}/bin/arabica";
          };
          monitoring = import ./nix/monitoring.nix { inherit pkgs; };
        }
      );
      nixosModules = {
        arabica = import ./nix/module.nix;
        arabica-tab = import ./nix/tab-service.nix;
        arabica-record-index = import ./nix/record-index-module.nix;
        default = self.nixosModules.arabica;
      };
    };
}
