{ config, lib, ... }:
{
  imports = [
    ./tab-service.nix
  ]
  ++
    map
      (
        name: lib.mkAliasOptionModule [ "services" "arabica" "tab" name ] [ "services" "arabica-tab" name ]
      )
      [
        "package"
        "port"
        "collections"
        "jetstreamUrl"
        "lightRailUrl"
        "resyncParallelism"
        "adminPasswordFile"
        "environmentFiles"
      ];

  options.services.arabica.tab.enable = lib.mkEnableOption "the app-gated Tab sidecar";
  config.services.arabica-tab.enable = lib.mkIf (
    config.services.arabica.enable && config.services.arabica.tab.enable
  ) true;
}
