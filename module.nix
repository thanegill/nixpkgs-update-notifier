{
  config,
  lib,
  pkgs,
  utils,
  ...
}:
{
  options = {
    services.nixpkgs-update-notifier = {
      enable = lib.mkEnableOption "nixpkgs-update-notifier";
      apprise = lib.mkOption {
        description = "Notifications via Apprise, e.g. by email or to a Matrix room";
        type = lib.types.submodule {
          options = {
            urlFile = lib.mkOption {
              description = "Absolute path of a file with the Apprise URL to send notifications to, outside of the Nix store. It is read by systemd, so it can be owned by root.";
              # A path literal would be copied to the store, which everyone can read.
              type = lib.types.addCheck lib.types.str (p: lib.hasPrefix "/" p && !lib.hasPrefix builtins.storeDir p) // {
                description = "absolute path outside of the Nix store, as a string";
              };
              example = "/run/secrets/apprise-url";
            };
            follow = lib.mkOption {
              description = "GitHub handle of the maintainer whose packages to send notifications for.";
              type = with lib.types; nullOr str;
              default = null;
            };
            packages = lib.mkOption {
              description = "Additional packages to send notifications for.";
              type = with lib.types; listOf str;
              default = [ ];
            };
            digest = lib.mkOption {
              description = "Collect failures for this long before sending them as one notification. If null, they are sent after each check for errors.";
              type = with lib.types; nullOr str;
              default = null;
              example = "168h";
            };
          };
        };
      };
      startAt = lib.mkOption {
        description = "When to check for errors, in the format of {manpage}`systemd.time(7)`. If null, the service runs all the time, and checks as often as `timers.check-errors` says. Otherwise a timer starts it, and it fails if something could not be checked or sent.";
        type = with lib.types; nullOr str;
        default = null;
        example = "daily";
      };
      dataDir = lib.mkOption {
        type = lib.types.path;
        default = "/var/lib/nixpkgs-update-notifier";
      };
      timers = lib.mkOption {
        description = "Timers";
        type = lib.types.submodule {
          options = {
            check-errors = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              default = null;
            };
            fetch-packages = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              default = null;
            };
          };
        };
      };

      debug = lib.mkOption {
        type = lib.types.bool;
        default = false;
      };

      systemdService = lib.mkOption {
        description = "Systemd service config";
        default = { };
        type = lib.types.submodule {
          options = {
            restartSec = lib.mkOption {
              description = "RestartSec";
              type = with lib.types; nullOr int;
              default = 10;
            };
            restartSteps = lib.mkOption {
              description = "RestartSteps";
              type = with lib.types; nullOr int;
              default = 10;
            };
            restartMaxDelaySec = lib.mkOption {
              description = "RestartMaxDelaySec";
              type = with lib.types; nullOr int;
              default = 300;
            };

            startLimitIntervalSec = lib.mkOption {
              description = "StartLimitIntervalSec";
              type = with lib.types; nullOr int;
              default = 3600;
            };
            startLimitBurst = lib.mkOption {
              description = "StartLimitBurst";
              type = with lib.types; nullOr int;
              default = 13;
            };
          };
        };
      };
    };
  };

  config =
    let
      cfg = config.services.nixpkgs-update-notifier;
      flag = name: value: lib.optionals (value != null) [ "-${name}" value ];
    in
    lib.mkIf cfg.enable {
      assertions = [
        {
          assertion = cfg.apprise.follow != null || cfg.apprise.packages != [ ];
          message = "services.nixpkgs-update-notifier: set apprise.follow, apprise.packages, or both.";
        }
        {
          assertion = cfg.startAt == null || (cfg.timers.check-errors == null && cfg.timers.fetch-packages == null);
          message = "services.nixpkgs-update-notifier: timers has no effect if startAt is set.";
        }
      ];

      users.users.nixpkgs-update-notifier = {
        isSystemUser = true;
        group = "nixpkgs-update-notifier";
        description = "nixpkgs-update-notifier service user";
      };

      users.groups.nixpkgs-update-notifier = { };

      systemd.services.nixpkgs-update-notifier = {
        wantedBy = lib.mkIf (cfg.startAt == null) [ "multi-user.target" ];
        after = [ "network-online.target" ];
        wants = [ "network-online.target" ];
        startAt = lib.mkIf (cfg.startAt != null) cfg.startAt;
        serviceConfig = lib.optionalAttrs (cfg.startAt == null) {
          Restart = "on-failure";
          RestartSec = cfg.systemdService.restartSec;
          RestartSteps = cfg.systemdService.restartSteps;
          RestartMaxDelaySec = cfg.systemdService.restartMaxDelaySec;

          # emitted by `fatal`
          RestartPreventExitStatus = [ 100 ];
        } // {
          Type = if cfg.startAt == null then "simple" else "oneshot";
          LoadCredential = "apprise-url:${cfg.apprise.urlFile}";
          # %d is the directory with the credentials, so it must not be escaped.
          ExecStart = "${lib.getExe pkgs.nixpkgs-update-notifier} -apprise.url-file %d/apprise-url ${utils.escapeSystemdExecArgs (
            lib.optional (cfg.startAt != null) "-once"
            ++ flag "apprise.follow" cfg.apprise.follow
            ++ lib.optionals (cfg.apprise.packages != [ ]) [ "-apprise.packages" (lib.concatStringsSep "," cfg.apprise.packages) ]
            ++ flag "apprise.digest" cfg.apprise.digest
            ++ [ "-db" "${cfg.dataDir}/data.db" ]
            ++ flag "timers.check-errors" cfg.timers.check-errors
            ++ flag "timers.fetch-packages" cfg.timers.fetch-packages
            ++ lib.optional cfg.debug "-debug"
          )}";
          StateDirectory = "nixpkgs-update-notifier";
          User = "nixpkgs-update-notifier";
          Group = "nixpkgs-update-notifier";
        };
        unitConfig = lib.mkIf (cfg.startAt == null) {
          StartLimitIntervalSec = cfg.systemdService.startLimitIntervalSec;
          StartLimitBurst = cfg.systemdService.startLimitBurst;
        };
      };

      systemd.timers.nixpkgs-update-notifier = lib.mkIf (cfg.startAt != null) {
        timerConfig.Persistent = true;
      };
    };
}
