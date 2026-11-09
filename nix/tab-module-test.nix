{ pkgs }:
let
  inherit (pkgs) lib;
  fakeTab = pkgs.writeShellScriptBin "tab" ''
    test "$TAB_ADMIN_PASSWORD" = test-password
  '';
  evaluate =
    settings:
    (import "${pkgs.path}/nixos/lib/eval-config.nix" {
      system = pkgs.stdenv.hostPlatform.system;
      modules = [
        ./module.nix
        {
          services.arabica = {
            package = pkgs.hello;
            oauth.clientId = "https://example.test/client-metadata.json";
            oauth.redirectUri = "https://example.test/oauth/callback";
            tab.package = fakeTab;
            tab.adminPasswordFile = lib.mkDefault "/run/secrets/tab-password";
          };
          system.stateVersion = "26.05";
        }
        settings
      ];
    }).config;
  disabled = evaluate { services.arabica.enable = true; };
  parentDisabled = evaluate { services.arabica.tab.enable = true; };
  enabled = evaluate {
    services.arabica.enable = true;
    services.arabica.tab.enable = true;
  };
  custom = evaluate {
    services.arabica.enable = true;
    services.arabica.tab = {
      enable = true;
      port = 2490;
      collections = [ "org.example.record" ];
      jetstreamUrl = "wss://jetstream.example.test";
      lightRailUrl = "https://lightrail.example.test";
      resyncParallelism = 1;
      environmentFiles = [ "/run/secrets/tab.env" ];
    };
  };
  empty = evaluate {
    services.arabica.enable = true;
    services.arabica.tab.enable = true;
    services.arabica.tab.collections = [ ];
  };
  collision = evaluate {
    services.arabica.enable = true;
    services.arabica.tab.enable = true;
    services.arabica.tab.port = 18910;
  };
  missingPassword = evaluate {
    services.arabica.enable = true;
    services.arabica.tab.enable = true;
    services.arabica.tab.adminPasswordFile = null;
  };
  wildcard = evaluate {
    services.arabica.enable = true;
    services.arabica.tab.enable = true;
    services.arabica.tab.collections = [ "social.arabica.*" ];
  };
  service = enabled.systemd.services.arabica-tab;
  startupScript = pkgs.writeShellScript "tab-module-startup-test" service.script;
  expectedCollections = lib.sort builtins.lessThan (
    map
      (name: (builtins.fromJSON (builtins.readFile (../lexicons/social/arabica/alpha + "/${name}"))).id)
      (
        lib.filter (name: lib.hasSuffix ".json" name) (
          builtins.attrNames (builtins.readDir ../lexicons/social/arabica/alpha)
        )
      )
  );
in
assert !(disabled.systemd.services ? arabica-tab);
assert !(parentDisabled.systemd.services ? arabica-tab);
assert service.environment.TAB_COLLECTION_FILTERS == lib.concatStringsSep "," expectedCollections;
assert
  service.environment.TAB_LIGHT_RAIL_SIGNAL_COLLECTIONS == service.environment.TAB_COLLECTION_FILTERS;
assert service.environment.TAB_DISABLE_ACKS == "false";
assert service.environment.TAB_FULL_NETWORK == "false";
assert service.environment.TAB_NO_REPLAY == "false";
assert service.serviceConfig.DynamicUser;
assert service.serviceConfig.Restart == "always";
assert service.serviceConfig.LoadCredential == [ "admin-password:/run/secrets/tab-password" ];
assert lib.hasInfix ''TAB_ADMIN_PASSWORD=$(<"$CREDENTIALS_DIRECTORY/admin-password")''
  service.script;
assert lib.hasInfix ''[ -z "$TAB_ADMIN_PASSWORD" ]'' service.script;
assert lib.any (
  a: !a.assertion && lib.hasInfix "adminPasswordFile" a.message
) missingPassword.assertions;
assert service.serviceConfig.StateDirectory == "arabica-tab";
assert service.serviceConfig.StateDirectoryMode == "0700";
assert lib.hasInfix "127.0.0.1:2480" service.script;
assert lib.hasInfix "sqlite:///var/lib/arabica-tab/tab.db" service.script;
assert lib.hasInfix "--ident-cache-size" service.script;
assert enabled.networking.firewall.allowedTCPPorts == [ ];
assert !(enabled.systemd.services.arabica.environment ? ARABICA_TAB_URL);
assert
  enabled.systemd.services.arabica.environment == disabled.systemd.services.arabica.environment;
assert !(lib.elem "arabica-tab.service" enabled.systemd.services.arabica.requires);
assert
  custom.systemd.services.arabica-tab.environment.TAB_COLLECTION_FILTERS == "org.example.record";
assert
  custom.systemd.services.arabica-tab.environment.TAB_JETSTREAM_URL == "wss://jetstream.example.test";
assert
  custom.systemd.services.arabica-tab.environment.TAB_LIGHT_RAIL_URL
  == "https://lightrail.example.test";
assert custom.systemd.services.arabica-tab.environment.TAB_RESYNC_PARALLELISM == "1";
assert
  custom.systemd.services.arabica-tab.serviceConfig.EnvironmentFile == [ "/run/secrets/tab.env" ];
assert lib.hasInfix "127.0.0.1:2490" custom.systemd.services.arabica-tab.script;
assert lib.any (a: !a.assertion && lib.hasInfix "must not be empty" a.message) empty.assertions;
assert lib.any (a: !a.assertion && lib.hasInfix "different ports" a.message) collision.assertions;
assert
  !(builtins.tryEval (builtins.deepSeq wildcard.systemd.services.arabica-tab.environment true))
  .success;
pkgs.runCommand "arabica-tab-module-check" { } ''
  export CREDENTIALS_DIRECTORY="$TMPDIR/credentials"
  mkdir "$CREDENTIALS_DIRECTORY"
  if ${startupScript}; then
    echo "startup accepted a missing password" >&2
    exit 1
  fi
  touch "$CREDENTIALS_DIRECTORY/admin-password"
  if ${startupScript}; then
    echo "startup accepted an empty password" >&2
    exit 1
  fi
  printf '%s\n' test-password > "$CREDENTIALS_DIRECTORY/admin-password"
  TAB_ADMIN_PASSWORD=wrong-password ${startupScript}
  touch "$out"
''
