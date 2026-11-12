{
  pkgs,
  tab,
  arabica-index,
}:
pkgs.writeShellApplication {
  name = "arabica-backfill";
  runtimeInputs = [
    pkgs.coreutils
    pkgs.util-linux
    pkgs.openssl
    tab
    arabica-index
  ];
  text = builtins.readFile ./backfill.sh;
}
