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
          packages = [ pkgs.go pkgs.gopls pkgs.delve (pkgs.lib.getBin pkgs.postgresql) pkgs.sqlite pkgs.curl pkgs.jq ];
          shellHook = ''
            export GOPATH="$PWD/.cache/go"
            export GOCACHE="$PWD/.cache/go-build"
          '';
        };
      });
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          goModule = { pname, sources, vendorHash }: pkgs.buildGoModule {
            inherit pname vendorHash;
            version = "0.1.0";
            src = pkgs.lib.fileset.toSource {
              root = ./.;
              fileset = pkgs.lib.fileset.unions ([ ./go.mod ./go.sum ] ++ sources);
            };
            subPackages = [ "cmd/${pname}" ];
            env.CGO_ENABLED = "0";
            nativeCheckInputs = [ (pkgs.lib.getBin pkgs.postgresql) ];
            checkPhase = ''
              runHook preCheck
              CGO_ENABLED=1 go test -race ./...
              go vet ./...
              runHook postCheck
            '';
          };
          assistant-tools = goModule {
            pname = "assistant-tools";
            sources = [ ./cmd/assistant-tools (pkgs.lib.fileset.difference ./internal ./internal/overview) ];
            vendorHash = "sha256-x8QELIRnkqOzsKJ8gTfnhO+qgmXCZVHu/AJSwOcTPyA=";
          };
          assistant-overview = goModule {
            pname = "assistant-overview";
            sources = [ ./cmd/assistant-overview ./internal/overview ./internal/db ./internal/dbtest ];
            vendorHash = "sha256-8rDv1K2pCcqMENsL2HlJyph+mx88zJ1d2j551x3sE2g=";
          };
        in {
          default = assistant-tools;
          inherit assistant-tools assistant-overview;
        } // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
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
          overview-container = pkgs.dockerTools.buildLayeredImage {
            name = "assistant-overview";
            tag = "local";
            config = {
              Entrypoint = [ "${assistant-overview}/bin/assistant-overview" ];
              User = "1000:1000";
              ExposedPorts = { "8080/tcp" = {}; };
              Labels."org.opencontainers.image.source" = "https://github.com/nsc99/pa";
            };
          };
        });
      checks = forAllSystems (system: {
        build = self.packages.${system}.default;
        overview = self.packages.${system}.assistant-overview;
      });
    };
}
