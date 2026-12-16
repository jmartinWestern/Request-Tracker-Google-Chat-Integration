{
  description = "RT Connect Google Chat integration";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = import nixpkgs { inherit system; };
        lib = pkgs.lib;
        source = lib.cleanSourceWith {
          src = ./.;
          filter = path: type:
            let
              relative = lib.removePrefix "${toString ./.}/" (toString path);
              name = baseNameOf path;
            in
              name != ".git"
              && name != "node_modules"
              && name != "dist"
              && name != "build"
              && name != ".aistudio"
              && !(lib.hasPrefix ".env" name)
              && relative != "data/store.json";
        };
        package = pkgs.buildNpmPackage {
          pname = "request-tracker-google-chat-integration";
          version = "0.1.0";
          src = source;
          npmDepsHash = "sha256-pUd8LufmA+aggtn+GO+chuu+ejzPUDipgEz/HfyEt6M=";
          npmFlags = [ "--legacy-peer-deps" ];
          nativeBuildInputs = [ pkgs.makeWrapper pkgs.go ];
          npmBuildScript = "build";
          buildPhase = ''
            runHook preBuild
            npm run build
            go build -trimpath -ldflags "-s -w" -o request-tracker-google-chat ./cmd/rtconnect
            runHook postBuild
          '';
          doCheck = true;
          checkPhase = ''
            runHook preCheck
            go test ./...
            go vet ./...
            runHook postCheck
          '';
          installPhase = ''
            runHook preInstall
            runtimeRoot="$out/lib/request-tracker-google-chat-integration"
            mkdir -p "$runtimeRoot" "$out/bin"
            cp -r dist "$runtimeRoot/"
            cp request-tracker-google-chat "$out/bin/"
            makeWrapper "$out/bin/request-tracker-google-chat" "$out/bin/request-tracker-google-chat-wrapper" \
              --set STATIC_DIR "$runtimeRoot/dist"
            mv "$out/bin/request-tracker-google-chat-wrapper" "$out/bin/request-tracker-google-chat"
            runHook postInstall
          '';
        };
      in {
        packages.default = package;
        checks.default = package;
      }
    ) // {
      nixosModules.default = import ./nix/module.nix { inherit self; };
    };
}
