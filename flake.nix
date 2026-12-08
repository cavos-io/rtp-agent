{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = {
    nixpkgs,
    flake-utils,
    ...
  }:
    flake-utils.lib.eachDefaultSystem (
      system: let
        pkgs = import nixpkgs {inherit system;};

        libraryDependencies = with pkgs; [
          libogg
          libopus
          onnxruntime
          opusfile
          portaudio
          pkg-config
        ] ++ pkgs.lib.optionals pkgs.stdenv.isLinux [
          llvmPackages.libcxx
          libunwind
        ] ++ pkgs.lib.optionals (pkgs.stdenv.isLinux && pkgs ? libcxxabi) [
          libcxxabi
        ] ++ pkgs.lib.optionals (pkgs.stdenv.isLinux && pkgs.llvmPackages ? libcxxabi) [
          llvmPackages.libcxxabi
        ];

        soExt =
          if pkgs.stdenv.isDarwin
          then "dylib"
          else "so";
      in {
        formatter = pkgs.alejandra;

        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go_1_26
            ffmpeg
            (python3.withPackages (ps: [ps.pydantic]))
          ] ++ libraryDependencies;

          shellHook = ''
            export CGO_ENABLED=1
            export ONNXRUNTIME_LIB_PATH="${pkgs.onnxruntime}/lib/libonnxruntime.${soExt}"
          '';
        };
      }
    );
}
