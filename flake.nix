{
  description = "Candela — Open-source LLM observability platform";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    rust-overlay = {
      url = "github:oxalica/rust-overlay";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs = { self, nixpkgs, flake-utils, rust-overlay }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        overlays = [ (import rust-overlay) ];
        pkgs = import nixpkgs { inherit system overlays; };

        rustToolchain = pkgs.rust-bin.stable.latest.default.override {
          extensions = [ "rust-src" "rust-analyzer" ];
        };

        # BigQuery schema generator for protobuf (not in nixpkgs).
        protoc-gen-bq-schema = pkgs.buildGoModule rec {
          pname = "protoc-gen-bq-schema";
          version = "3.1.0";
          src = pkgs.fetchFromGitHub {
            owner = "GoogleCloudPlatform";
            repo = "protoc-gen-bq-schema";
            rev = "v${version}";
            sha256 = "sha256-fsnCGv9C5S+/VcBr88IXZTvgcMacQ2x4fnV3NyHrwSk=";
          };
          vendorHash = "sha256-nGAX1r6JgjZ0w9McpICd8nP+oWqu9PY6hSqTztm3s70=";
        };

        # Proto-to-domain-type code generator (not in nixpkgs).
        protoc-gen-proto2type = pkgs.buildGoModule rec {
          pname = "protoc-gen-proto2type";
          version = "0.4.2";
          src = pkgs.fetchFromGitHub {
            owner = "protocgen";
            repo = "proto2type";
            rev = "v${version}";
            sha256 = "sha256-0Yq2XW73DyHyk1+hawqHLCfuIKkllS8rFnFHVeYwn/Y=";
          };
          vendorHash = "sha256-onh/RLIot3ig4bXZfmdc0SPEePtxfOR0RQNHxMMfF1Y=";
          postInstall = ''
            mv $out/bin/proto2type $out/bin/protoc-gen-proto2type
          '';
        };
      in
      {
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            # Go
            go_1_27
            gopls
            golangci-lint
            gotools
            govulncheck
            actionlint

            # Protobuf / Buf
            buf
            protobuf
            protoc-gen-bq-schema
            protoc-gen-proto2type

            # Node.js (for web UI)
            nodejs_22
            pnpm_11

            # Python (for eval engine)
            python312
            python312Packages.pip
            python312Packages.virtualenv
            uv

            # Infrastructure tools
            opentofu    # Open-source Terraform fork (BSL-free, same CLI as `tofu`)
            docker-compose
            cloudflared
            grpcurl
            # The Nix-managed SDK blocks 'gcloud components install', so the
            # Firestore emulator must be bundled at derivation time.
            (google-cloud-sdk.withExtraComponents [
              google-cloud-sdk.components.cloud-firestore-emulator
            ])
            jdk25_headless    # Required by the Firestore emulator (Java 25+ JRE)
            jq
            yq-go
            hurl              # HTTP functional test runner (Go/Rust parity suite)

            # Rust
            rustToolchain
            cargo-deny

            # Git
            git
            gh
            lefthook
            editorconfig-checker
          ];

          shellHook = ''
            # Install lefthook git hooks (only if not already present)
            if [ -d .git ] && ! grep -q 'LEFTHOOK' .git/hooks/pre-commit 2>/dev/null; then
              lefthook install 2>/dev/null
            fi

            echo "🕯️  Candela dev shell ready"
            echo "   Go:     $(go version | cut -d' ' -f3)"
            echo "   Rust:   $(rustc --version | cut -d' ' -f2)"
            echo "   Buf:    $(buf --version 2>&1)"
            echo "   Node:   $(node --version)"
            echo "   Python: $(python3 --version | cut -d' ' -f2)"
            echo "   Hurl:   $(hurl --version | head -1)"
          '';
        };

      }
    );
}
