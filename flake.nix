{
  description = "assistant-tools: MCP tools and scheduler for the lab Telegram assistant";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "aarch64-darwin" "aarch64-linux" "x86_64-linux" ];
      forAllSystems = nixpkgs.lib.genAttrs systems;
    in {
      devShells = forAllSystems (system: let pkgs = nixpkgs.legacyPackages.${system}; in {
        default = pkgs.mkShell {
          # postgresql: tests start a throwaway cluster (internal/dbtest).
          packages = [ pkgs.go pkgs.gopls pkgs.delve (pkgs.lib.getBin pkgs.postgresql) pkgs.curl pkgs.jq ];
          shellHook = ''
            export GOPATH="$PWD/.cache/go"
            export GOCACHE="$PWD/.cache/go-build"
          '';
        };
      });
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          assistant-tools = pkgs.buildGoModule {
            pname = "assistant-tools";
            version = "0.1.0";
            src = pkgs.lib.fileset.toSource {
              root = ./.;
              fileset = pkgs.lib.fileset.unions [ ./cmd ./internal ./go.mod ./go.sum ];
            };
            vendorHash = "sha256-R1OIM61TG6wnTWTJtdszpUxyf69tRtlP63btyQNKvaY=";
            subPackages = [ "cmd/assistant-tools" ];
            # Static binary: the image contains nothing but it and CA certificates.
            env.CGO_ENABLED = "0";
            nativeCheckInputs = [ (pkgs.lib.getBin pkgs.postgresql) ];
            checkPhase = ''
              runHook preCheck
              # -race needs cgo; the binary itself stays static.
              CGO_ENABLED=1 go test -race ./...
              go vet ./...
              runHook postCheck
            '';
          };
        in {
          default = assistant-tools;
          inherit assistant-tools;
        } // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          # No shell, no writable paths: runs with a read-only root filesystem.
          container = pkgs.dockerTools.buildLayeredImage {
            name = "assistant-tools";
            tag = "local";
            contents = [ pkgs.cacert ];
            config = {
              Entrypoint = [ "${assistant-tools}/bin/assistant-tools" ];
              User = "10001:10001";
              Env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
              ExposedPorts = { "8080/tcp" = {}; "9090/tcp" = {}; };
              Labels."org.opencontainers.image.source" = "https://github.com/nsc99/pa";
            };
          };
        });
      checks = forAllSystems (system: { build = self.packages.${system}.default; });
    };
}
