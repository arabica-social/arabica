{ lib, buildGo127Module }:
buildGo127Module {
  pname = "arabica-index";
  version = "0.1.0";
  src = lib.cleanSourceWith {
    src = ../.;
    filter = import ./source-filter.nix { root = ../.; };
  };
  vendorHash = "sha256-pLotCDANif8kAKFN0mPjlPAMJ10Nd9xUDJgwavOsd9U=";
  subPackages = [ "cmd/arabica-index" ];
  checkPhase = ''
    runHook preCheck
    go test -count=1 ./internal/recordindex ./cmd/arabica-index
    runHook postCheck
  '';
  meta = {
    description = "Shared Arabica record index and replay service";
    license = lib.licenses.mit;
    platforms = lib.platforms.linux;
    mainProgram = "arabica-index";
  };
}
