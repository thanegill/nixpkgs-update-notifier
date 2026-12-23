{
  config,
  lib,
  pkgs,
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
              description = "File with the Apprise URL to send notifications to. It is read by systemd, so it can be owned by root.";
              type = lib.types.path;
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
    in
    lib.mkIf cfg.enable {
      assertions = [
        {
          assertion = cfg.apprise.follow != null || cfg.apprise.packages != [ ];
          message = "services.nixpkgs-update-notifier: set apprise.follow, apprise.packages, or both.";
        }
      ];

      users.users.nixpkgs-update-notifier = {
        isSystemUser = true;
        group = "nixpkgs-update-notifier";
        description = "nixpkgs-update-notifier service user";
      };

      users.groups.nixpkgs-update-notifier = { };

      systemd.services.nixpkgs-update-notifier = {
        wantedBy = [ "multi-user.target" ];
        after = [ "network.target" ];
        serviceConfig = {
          Restart = "on-failure";
          RestartSec = cfg.systemdService.restartSec;
          RestartSteps = cfg.systemdService.restartSteps;
          RestartMaxDelaySec = cfg.systemdService.restartMaxDelaySec;

          # emitted by `fatal`
          RestartPreventExitStatus = [ 100 ];
          LoadCredential = "apprise-url:${cfg.apprise.urlFile}";
          ExecStart = toString [
            (lib.getExe pkgs.nixpkgs-update-notifier)
            "-apprise.url-file %d/apprise-url"
            (lib.optionalString (cfg.apprise.follow != null) "-apprise.follow ${cfg.apprise.follow}")
            (lib.optionalString (cfg.apprise.packages != [ ]) "-apprise.packages ${lib.concatStringsSep "," cfg.apprise.packages}")
            (lib.optionalString (cfg.apprise.digest != null) "-apprise.digest ${cfg.apprise.digest}")
            "-db ${cfg.dataDir}/data.db"
            (lib.optionalString (cfg.timers.check-errors != null) "-timers.check-errors ${cfg.timers.check-errors}")
            (lib.optionalString (cfg.timers.fetch-packages != null) "-timers.fetch-packages ${cfg.timers.fetch-packages}")
            (lib.optionalString cfg.debug "-debug")
          ];
          StateDirectory = "nixpkgs-update-notifier";
          User = "nixpkgs-update-notifier";
          Group = "nixpkgs-update-notifier";
        };
        unitConfig = {
          StartLimitIntervalSec = cfg.systemdService.startLimitIntervalSec;
          StartLimitBurst = cfg.systemdService.startLimitBurst;
        };
      };
    };
}
