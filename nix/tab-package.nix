{
  lib,
  buildGo127Module,
  fetchzip,
}:

buildGo127Module rec {
  pname = "tab";
  version = "0-unstable-7ede8e6";

  src = fetchzip {
    url = "https://tangled.org/pds.dad/tab/archive/7ede8e692a46f63bdbc5ee8e35666d5c5ac90eec.tar.gz";
    hash = "sha256-Np3ZNYVf9w+MZwWzkH9mZZIV41gNwd4A6k90Yv/B6Mc=";
  };

  vendorHash = "sha256-UwRJgDwi6B7CKJppj2Yf0ROOBHSsCiLvJsnxEM5Boj8=";
  subPackages = [ "cmd/tab" ];
  env.CGO_ENABLED = "1";
  tags = [ "timetzdata" ];
  ldflags = [
    "-s"
    "-w"
  ];

  meta = {
    description = "Diet AT Protocol sync utility with Light Rail and Jetstream support";
    homepage = "https://tangled.org/pds.dad/tab";
    license = with lib.licenses; [
      mit
      asl20
    ];
    mainProgram = "tab";
    platforms = lib.platforms.linux;
  };
}
