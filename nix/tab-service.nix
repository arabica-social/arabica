{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.arabica-tab;
  collectionType = lib.types.strMatching "[a-zA-Z][a-zA-Z0-9-]*(\\.[a-zA-Z][a-zA-Z0-9-]*){2,}";
in
{
  options.services.arabica-tab = {
    enable = lib.mkEnableOption "the standalone Tab synchronization service";
    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./tab-package.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./tab-package.nix { }";
      description = "Pinned Bailey Townsend Tab package.";
    };
    port = lib.mkOption {
      type = lib.types.port;
      default = 2480;
      description = "Localhost-only Tab HTTP/WebSocket port. No firewall port is opened.";
    };
    collections = lib.mkOption {
      type = lib.types.listOf collectionType;
      default = [
        "social.arabica.alpha.bean"
        "social.arabica.alpha.brew"
        "social.arabica.alpha.brewer"
        "social.arabica.alpha.comment"
        "social.arabica.alpha.grinder"
        "social.arabica.alpha.like"
        "social.arabica.alpha.recipe"
        "social.arabica.alpha.roaster"
      ];
      description = ''
        Exact collection NSIDs used for both Lightrail discovery and Jetstream
        delivery filtering. Wildcards are not accepted for discovery. Expanding
        this list requires resyncing already tracked repositories.
      '';
    };
    jetstreamUrl = lib.mkOption {
      type = lib.types.strMatching "(https?|wss?)://.+";
      default = "https://jetstream1.us-east.bsky.network";
      description = "Jetstream input. Live events are not cryptographically verified.";
    };
    lightRailUrl = lib.mkOption {
      type = lib.types.strMatching "https?://.+";
      default = "https://lightrail.microcosm.blue";
      description = "Lightrail service supporting discovery across multiple collections.";
    };
    resyncParallelism = lib.mkOption {
      type = lib.types.ints.positive;
      default = 2;
      description = "Concurrent PDS backfill workers; kept conservative for a shared host.";
    };
    adminPasswordFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        Required runtime file containing the Tab admin password. Loaded through
        systemd credentials and rejected if empty. Use a string path (for example
        a sops-nix secret), not a Nix path or literal secret in the Nix store.
      '';
      example = "/run/secrets/arabica-tab-password";
    };
    environmentFiles = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = ''
        Additional runtime systemd environment files. Use string paths to keep
        secrets out of the Nix store. These files can override TAB_* environment
        settings except the credential-managed password; preserve filtering and acks.
      '';
      example = [ "/run/secrets/arabica-tab.env" ];
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = cfg.adminPasswordFile != null && cfg.adminPasswordFile != "";
        message = "services.arabica-tab.adminPasswordFile must name a nonempty runtime password file.";
      }
      {
        assertion = cfg.collections != [ ];
        message = "services.arabica-tab.collections must not be empty (unfiltered ingestion is not intended).";
      }
      {
        assertion =
          !(lib.attrByPath [ "services" "arabica" "enable" ] false config)
          || cfg.port != config.services.arabica.settings.port;
        message = "Arabica and Tab must use different ports.";
      }
    ];
    systemd.services.arabica-tab = {
      description = "Tab AT Protocol synchronization sidecar for Arabica";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      environment = {
        TAB_JETSTREAM_URL = cfg.jetstreamUrl;
        TAB_LIGHT_RAIL_URL = cfg.lightRailUrl;
        TAB_LIGHT_RAIL_SIGNAL_COLLECTIONS = lib.concatStringsSep "," cfg.collections;
        TAB_COLLECTION_FILTERS = lib.concatStringsSep "," cfg.collections;
        TAB_FULL_NETWORK = "false";
        TAB_DISABLE_ACKS = "false";
        TAB_NO_REPLAY = "false";
        TAB_RESYNC_PARALLELISM = toString cfg.resyncParallelism;
        TAB_FIREHOSE_PARALLELISM = "2";
        TAB_OUTBOX_PARALLELISM = "1";
        TAB_MAX_DB_CONNS = "4";
      };
      script = ''
        TAB_ADMIN_PASSWORD=$(<"$CREDENTIALS_DIRECTORY/admin-password")
        if [ -z "$TAB_ADMIN_PASSWORD" ]; then
          echo "Tab admin password must not be empty" >&2
          exit 1
        fi
        export TAB_ADMIN_PASSWORD
        exec ${
          lib.escapeShellArgs [
            "${cfg.package}/bin/tab"
            "run"
            "--bind"
            "127.0.0.1:${toString cfg.port}"
            "--db-url"
            "sqlite:///var/lib/arabica-tab/tab.db"
            "--ident-cache-size"
            "10000"
          ]
        }
      '';
      serviceConfig = {
        Type = "simple";
        LoadCredential = lib.optional (
          cfg.adminPasswordFile != null
        ) "admin-password:${cfg.adminPasswordFile}";
        DynamicUser = true;
        StateDirectory = "arabica-tab";
        StateDirectoryMode = "0700";
        WorkingDirectory = "/var/lib/arabica-tab";
        EnvironmentFile = cfg.environmentFiles;
        Restart = "always";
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
