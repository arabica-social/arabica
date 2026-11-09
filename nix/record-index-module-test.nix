{ pkgs }:
let
  inherit (pkgs) lib;
  evaluate =
    modules:
    (import "${pkgs.path}/nixos/lib/eval-config.nix" {
      system = pkgs.stdenv.hostPlatform.system;
      modules = modules ++ [ { system.stateVersion = "26.05"; } ];
    }).config;
  standalone = evaluate [
    ./record-index-module.nix
    {
      services.arabica-record-index = {
        enable = true;
        package = pkgs.hello;
        passwordFile = "/run/secrets/reader";
        tabPasswordFile = "/run/secrets/tab";
        tabUrl = "wss://tab.example.test/channel";
      };
    }
  ];
  app = {
    services.arabica = {
      enable = true;
      package = pkgs.hello;
      oauth.clientId = "https://example.test/client-metadata.json";
      oauth.redirectUri = "https://example.test/oauth/callback";
    };
  };
  disabled = evaluate [ ./module.nix ];
  local = evaluate [
    ./module.nix
    app
    {
      services.arabica-record-index = {
        enable = true;
        package = pkgs.hello;
        manageTab = true;
        passwordFile = "/run/secrets/reader";
      };
      services.arabica-tab = {
        package = pkgs.hello;
        port = 2490;
        adminPasswordFile = "/run/secrets/tab";
      };
      services.arabica.recordIndex.useLocal = true;
      services.arabica.tab.enable = true;
    }
  ];
  remote = evaluate [
    ./module.nix
    app
    {
      services.arabica.recordIndex = {
        url = "https://index.example.test";
        passwordFile = "/run/secrets/remote-reader";
      };
    }
  ];
  notSelected = evaluate [
    ./module.nix
    app
    {
      services.arabica-record-index.enable = true;
      services.arabica-record-index.passwordFile = "/run/secrets/reader";
      services.arabica-record-index.tabPasswordFile = "/run/secrets/tab";
    }
  ];
  missing = evaluate [
    ./record-index-module.nix
    { services.arabica-record-index.enable = true; }
  ];
  missingReader = evaluate [
    ./module.nix
    app
    { services.arabica.recordIndex.url = "https://index.example.test"; }
  ];
  insecureReader = evaluate [
    ./module.nix
    app
    {
      services.arabica.recordIndex.url = "http://index.example.test";
      services.arabica.recordIndex.passwordFile = "/run/secrets/reader";
    }
  ];
  sameSecret = evaluate [
    ./record-index-module.nix
    {
      services.arabica-record-index = {
        enable = true;
        passwordFile = "/run/secrets/password";
        tabPasswordFile = "/run/secrets/password";
      };
    }
  ];
  localDisabled = evaluate [
    ./module.nix
    app
    { services.arabica.recordIndex.useLocal = true; }
  ];
  failed = fragment: cfg: lib.any (a: !a.assertion && lib.hasInfix fragment a.message) cfg.assertions;
  service = standalone.systemd.services.arabica-record-index;
in
assert !(disabled.systemd.services ? arabica-record-index);
assert !(disabled.systemd.services ? arabica-tab);
assert !(disabled.systemd.services ? arabica);
assert !(standalone.systemd.services ? arabica);
assert !(standalone.systemd.services ? arabica-tab);
assert !(failed "services.arabica-record-index" standalone);
assert service.environment.ARABICA_INDEX_LISTEN == "127.0.0.1:2481";
assert service.environment.ARABICA_INDEX_DB_PATH == "/var/lib/arabica-record-index/index.db";
assert service.environment.ARABICA_INDEX_TAB_URL == "wss://tab.example.test/channel";
assert service.environment.ARABICA_INDEX_PASSWORD_FILE == "%d/reader-password";
assert service.environment.ARABICA_INDEX_TAB_PASSWORD_FILE == "%d/tab-password";
assert service.environment.ARABICA_INDEX_RETENTION_EVENTS == "100000";
assert
  service.serviceConfig.LoadCredential == [
    "reader-password:/run/secrets/reader"
    "tab-password:/run/secrets/tab"
  ];
assert service.serviceConfig.DynamicUser;
assert service.serviceConfig.StateDirectory == "arabica-record-index";
assert service.serviceConfig.StateDirectoryMode == "0700";
assert service.serviceConfig.UMask == "0077";
assert standalone.networking.firewall.allowedTCPPorts == [ ];
assert
  local.systemd.services.arabica-record-index.environment.ARABICA_INDEX_TAB_URL
  == "ws://127.0.0.1:2490/channel";
assert local.services.arabica-tab.enable;
assert lib.hasInfix "127.0.0.1:2490" local.systemd.services.arabica-tab.script;
assert
  local.systemd.services.arabica-record-index.serviceConfig.LoadCredential == [
    "reader-password:/run/secrets/reader"
    "tab-password:/run/secrets/tab"
  ];
assert
  local.systemd.services.arabica.environment.ARABICA_RECORD_INDEX_URL == "http://127.0.0.1:2481";
assert
  local.systemd.services.arabica.environment.ARABICA_RECORD_INDEX_PASSWORD_FILE
  == "%d/record-index-password";
assert
  local.systemd.services.arabica.serviceConfig.LoadCredential
  == [ "record-index-password:/run/secrets/reader" ];
assert local.networking.firewall.allowedTCPPorts == [ ];
assert
  remote.systemd.services.arabica.environment.ARABICA_RECORD_INDEX_URL
  == "https://index.example.test";
assert
  remote.systemd.services.arabica.serviceConfig.LoadCredential
  == [ "record-index-password:/run/secrets/remote-reader" ];
assert !(remote.systemd.services ? arabica-record-index);
assert !(remote.systemd.services ? arabica-tab);
assert !(notSelected.systemd.services.arabica.environment ? ARABICA_RECORD_INDEX_URL);
assert failed "passwordFile" missing;
assert failed "tabPasswordFile" missing;
assert failed "passwordFile" missingReader;
assert failed "HTTPS" insecureReader;
assert failed "separate credential" sameSecret;
assert failed "requires services.arabica-record-index.enable" localDisabled;
pkgs.runCommand "arabica-record-index-module-check" { } ''
  touch "$out"
''
