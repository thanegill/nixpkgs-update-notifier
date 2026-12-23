{ pkgs, version, ... }:

pkgs.buildGo127Module rec {
  pname = "nixpkgs-update-notifier";
  inherit version;

  src =
    let fs = pkgs.lib.fileset; in
    fs.toSource rec {
      root = ./.;
      fileset = fs.unions [
        ./COPYING
        ./README.md
        ./go.mod
        ./go.sum
        ./db
        ./testdata
        (fs.fileFilter (file: file.hasExt "go") root)
      ];
    };

  vendorHash = "sha256-jBIjG4nMkcogjZ2YOtmBiEmrYO/2MXdWYW+EdEXZ4nE=";

  # The tests start servers on localhost.
  __darwinAllowLocalNetworking = true;

  meta.mainProgram = pname;
}
