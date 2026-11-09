{ config, lib, ... }:
let
  cfg = config.services.arabica.recordIndex;
  index = config.services.arabica-record-index;
  selectedUrl = if cfg.useLocal then "http://${index.listen}" else cfg.url;
  selectedPassword = if cfg.useLocal then index.passwordFile else cfg.passwordFile;
  active = selectedUrl != null;
in
{
  options.services.arabica.recordIndex = {
    url = lib.mkOption {
      type = lib.types.nullOr (lib.types.strMatching "https?://.+");
      default = null;
      description = "Shared record-index HTTP URL; unset preserves Jetstream ingestion. Remote readers must use HTTPS.";
    };
    passwordFile = lib.mkOption {
      type = lib.types.nullOr (lib.types.strMatching "/[^\n]+");
      default = null;
      description = "Runtime absolute string path to the reader password, loaded through systemd credentials. Never use a Nix path literal.";
    };
    useLocal = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Explicitly use the enabled local record-index URL and reader password. Requires a loopback listen address.";
    };
  };
  config = lib.mkIf config.services.arabica.enable {
    assertions = [
      {
        assertion = !cfg.useLocal || index.enable;
        message = "services.arabica.recordIndex.useLocal requires services.arabica-record-index.enable.";
      }
      {
        assertion =
          !cfg.useLocal || builtins.match "(127\\.0\\.0\\.1|localhost):[0-9]+" index.listen != null;
        message = "services.arabica.recordIndex.useLocal requires a loopback host:port listen address.";
      }
      {
        assertion = !cfg.useLocal || (cfg.url == null && cfg.passwordFile == null);
        message = "Use either recordIndex.useLocal or explicit url/passwordFile, not both.";
      }
      {
        assertion = !active || (selectedPassword != null && selectedPassword != "");
        message = "services.arabica.recordIndex.passwordFile is required when its URL is set.";
      }
      {
        assertion = active || cfg.passwordFile == null;
        message = "services.arabica.recordIndex.passwordFile requires a URL.";
      }
      {
        assertion =
          !active
          || lib.hasPrefix "https://" selectedUrl
          ||
            builtins.match "http://(127[.]0[.]0[.]1|localhost|[[]::1[]])(:[0-9]+)?(/.*)?" selectedUrl != null;
        message = "Remote services.arabica.recordIndex.url must use HTTPS to protect reader credentials.";
      }
    ];
    systemd.services.arabica = lib.mkIf active {
      wants = lib.optional cfg.useLocal "arabica-record-index.service";
      after = lib.optional cfg.useLocal "arabica-record-index.service";
      serviceConfig.LoadCredential = lib.optional (
        selectedPassword != null
      ) "record-index-password:${selectedPassword}";
      environment = {
        ARABICA_RECORD_INDEX_URL = selectedUrl;
        ARABICA_RECORD_INDEX_PASSWORD_FILE = "%d/record-index-password";
      };
    };
  };
}
