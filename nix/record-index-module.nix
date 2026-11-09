{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.arabica-record-index;
  tab = config.services.arabica-tab;
  runtimePath = lib.types.nullOr (lib.types.strMatching "/[^\n]+");
  effectiveTabPassword = if cfg.manageTab then tab.adminPasswordFile else cfg.tabPasswordFile;
in
{
  imports = [ ./tab-service.nix ];
  options.services.arabica-record-index = {
    enable = lib.mkEnableOption "the standalone shared Arabica record index";
    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./record-index-package.nix { };
      description = "Standalone arabica-index package, without the SPA.";
    };
    listen = lib.mkOption {
      type = lib.types.str;
      default = "127.0.0.1:2481";
      description = "HTTP listen address. Use a TLS reverse proxy for remote readers; no firewall ports are opened.";
    };
    passwordFile = lib.mkOption {
      type = runtimePath;
      default = null;
      description = "Runtime absolute string path to the reader password, loaded as a systemd credential. Never use a Nix path literal.";
    };
    manageTab = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Enable the shared services.arabica-tab unit and use its local URL and admin password file. Does not start a second Tab.";
    };
    tabUrl = lib.mkOption {
      type = lib.types.strMatching "wss?://.+";
      default = "ws://127.0.0.1:2480/channel";
      description = "Existing Tab WebSocket URL; use wss for a remote deployment. Ignored with manageTab.";
    };
    tabPasswordFile = lib.mkOption {
      type = runtimePath;
      default = null;
      description = "Runtime absolute string path to the Tab password. Ignored with manageTab, which uses services.arabica-tab.adminPasswordFile.";
    };
    retentionEvents = lib.mkOption {
      type = lib.types.ints.between 1 10000000;
      default = 100000;
      description = "Maximum number of retained replay events; current records remain indexed.";
    };
  };
  config = lib.mkIf cfg.enable {
    services.arabica-tab.enable = lib.mkIf cfg.manageTab true;
    assertions = [
      {
        assertion = cfg.passwordFile != null;
        message = "services.arabica-record-index.passwordFile is required.";
      }
      {
        assertion = effectiveTabPassword != null && effectiveTabPassword != "";
        message = "services.arabica-record-index requires a tabPasswordFile or manageTab with services.arabica-tab.adminPasswordFile.";
      }
      {
        assertion =
          cfg.passwordFile == null
          || effectiveTabPassword == null
          || cfg.passwordFile != effectiveTabPassword;
        message = "Record-index reader and Tab passwords must use separate credential files.";
      }
      {
        assertion = !cfg.manageTab || cfg.listen != "127.0.0.1:${toString tab.port}";
        message = "Record index and Tab must use different listen addresses.";
      }
    ];
    systemd.services.arabica-record-index = {
      description = "Shared Arabica record index and replay";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ] ++ lib.optional cfg.manageTab "arabica-tab.service";
      after = [ "network-online.target" ] ++ lib.optional cfg.manageTab "arabica-tab.service";
      environment = {
        ARABICA_INDEX_LISTEN = cfg.listen;
        ARABICA_INDEX_DB_PATH = "/var/lib/arabica-record-index/index.db";
        ARABICA_INDEX_PASSWORD_FILE = "%d/reader-password";
        ARABICA_INDEX_TAB_URL =
          if cfg.manageTab then "ws://127.0.0.1:${toString tab.port}/channel" else cfg.tabUrl;
        ARABICA_INDEX_TAB_PASSWORD_FILE = "%d/tab-password";
        ARABICA_INDEX_RETENTION_EVENTS = toString cfg.retentionEvents;
      };
      serviceConfig = {
        ExecStart = "${cfg.package}/bin/arabica-index";
        LoadCredential =
          lib.optional (cfg.passwordFile != null) "reader-password:${cfg.passwordFile}"
          ++ lib.optional (effectiveTabPassword != null) "tab-password:${effectiveTabPassword}";
        DynamicUser = true;
        StateDirectory = "arabica-record-index";
        StateDirectoryMode = "0700";
        WorkingDirectory = "/var/lib/arabica-record-index";
        Restart = "on-failure";
        RestartSec = "10s";
        UMask = "0077";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        RestrictNamespaces = true;
        LockPersonality = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        SystemCallArchitectures = "native";
        CapabilityBoundingSet = "";
      };
    };
  };
}
