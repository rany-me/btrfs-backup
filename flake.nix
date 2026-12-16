{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      treefmt-nix,
    }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "aarch64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      linuxSystems = builtins.filter (lib.hasSuffix "-linux") systems;
      forSystems = systems: f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      treefmtFor = forSystems systems (
        pkgs:
        treefmt-nix.lib.evalModule pkgs {
          projectRootFile = "flake.nix";
          programs.gofmt.enable = true;
          programs.deadnix.enable = true;
          programs.deadnix.priority = 1;
          programs.statix.enable = true;
          programs.statix.priority = 2;
          programs.nixfmt.enable = true;
          programs.nixfmt.priority = 3;
          programs.shellcheck.enable = true;
        }
      );
    in
    {
      overlays.default = final: _: { btrfs-backup-tools = final.callPackage ./package.nix { }; };
      nixosModules.default = ./module.nix;

      packages = forSystems linuxSystems (pkgs: rec {
        btrfs-backup-tools = pkgs.callPackage ./package.nix { };
        default = btrfs-backup-tools;
      });

      devShells = forSystems systems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.nil
            treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper
          ];
        };
      });

      formatter = forSystems systems (
        pkgs: treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper
      );
      checks =
        forSystems systems (pkgs: {
          formatting = treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.check self;
        })
        // forSystems linuxSystems (pkgs: {
          formatting = treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.check self;
          build = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
        });
    };
}
