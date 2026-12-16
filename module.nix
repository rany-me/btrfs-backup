{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.btrfs-backup;
  inherit (cfg)
    backupRoot
    hostName
    hosts
    sshPort
    ;
  backupTools = cfg.package;
  windowOf = name: cfg.transferWindows.${name} or null;

  retention = {
    minimum_days = cfg.retention.minimumDays;
    inherit (cfg.retention) days weeks months;
  };
  receiveLimits = {
    memory_bytes = cfg.receiveLimits.memoryBytes;
    inherit (cfg.receiveLimits) tasks;
    wall_seconds = cfg.receiveLimits.wallSeconds;
    active_seconds = cfg.receiveLimits.activeSeconds;
    idle_seconds = cfg.receiveLimits.idleSeconds;
  };

  mkBackupPath =
    source: pool: subvolume:
    "${backupRoot}/${source}/${pool}/${subvolume}";
  mkTargetUrl =
    source: pool: subvolume: target:
    "ssh://${hosts.${target}.address}:${toString sshPort}${mkBackupPath source pool subvolume}";
  subvolumeSettings = source: pool: subvolume: {
    snapshot_name = subvolume;
    target = lib.listToAttrs (
      map (
        target: lib.nameValuePair (mkTargetUrl source pool subvolume target) { }
      ) cfg.targets.${source}.${pool}.${subvolume}
    );
  };
  transferWindow = windowOf hostName;
  windowed = transferWindow != null;

  volumePools = lib.mapAttrs (_: pool: pool.name) cfg.pools;
  volumes = lib.mapAttrs (
    _: pool:
    let
      mkSubvolume = subvolumeSettings hostName pool.name;
    in
    {
      snapshot_dir = ".btrbk-snapshots";
      subvolume =
        lib.mapAttrs (_: mkSubvolume) pool.subvolumes
        // lib.listToAttrs (
          map (
            name: lib.nameValuePair "containers/${name}" (mkSubvolume "container-${name}")
          ) pool.statefulContainers
        );
    }
  ) cfg.pools;
  configuredSubvolumeNames = lib.mapAttrs' (
    mountPoint: volume:
    lib.nameValuePair volumePools.${mountPoint} (
      map (settings: settings.snapshot_name) (builtins.attrValues volume.subvolume)
    )
  ) volumes;
  sortStrings = lib.sort builtins.lessThan;
  localPools = lib.unique (builtins.attrValues volumePools);
  hostTargets =
    cfg.targets.${hostName}
      or (throw "services.btrfs-backup.targets has no entry for host ${hostName}");

  directTransfers = lib.concatLists (
    lib.mapAttrsToList (
      source: pools:
      lib.concatLists (
        lib.mapAttrsToList (
          pool: subvolumes:
          lib.concatLists (
            lib.mapAttrsToList (
              subvolume: targets:
              map (target: {
                inherit
                  pool
                  source
                  subvolume
                  target
                  ;
                sender = source;
              }) targets
            ) subvolumes
          )
        ) pools
      )
    ) cfg.targets
  );
  mirrorTransfers = lib.concatMap (
    mirror:
    map (subvolume: {
      inherit (mirror) pool source target;
      inherit subvolume;
      sender = mirror.relay;
    }) mirror.subvolumes
  ) cfg.mirrors;
  incomingTransfers = builtins.filter (transfer: transfer.target == hostName) (
    directTransfers ++ mirrorTransfers
  );
  transfersBySender = builtins.groupBy (transfer: transfer.sender) incomingTransfers;
  transferPath = transfer: mkBackupPath transfer.source transfer.pool transfer.subvolume;

  receiverRuntime = "/run/btrbk-receivers";
  receiverStaging = "${backupRoot}/.incoming";
  replicaLock =
    directory: "${receiverRuntime}/replica-${builtins.hashString "sha256" directory}.lock";
  senderLock = sender: kind: "${receiverRuntime}/${sender}-${kind}.lock";

  gatedMbuffer = pkgs.writeShellApplication {
    name = "mbuffer";
    text = ''
      exec ${backupTools}/bin/backup-window \
        run ${lib.getExe transferWindow} ${lib.getExe pkgs.mbuffer} -- "$@"
    '';
  };
  btrbkMbuffer = if windowed then gatedMbuffer else pkgs.mbuffer;
  # The confined receiver publishes a read-only snapshot of each staged
  # receive, which upstream btrbk rejects as a target for a full send.
  backupBtrbk = (pkgs.btrbk.override { mbuffer = btrbkMbuffer; }).overrideAttrs (old: {
    patches = (old.patches or [ ]) ++ [
      ./patches/btrbk-accept-published-full-receive-snapshots.patch
    ];
  });
  receiverPath = "${lib.makeBinPath [ btrbkMbuffer ]}:/run/wrappers/bin:/run/current-system/sw/bin";

  # btrbk configuration files: plain settings first, then nested sections.
  renderSettings =
    settings:
    lib.mapAttrsToList (name: value: "${name} ${value}") (
      lib.filterAttrs (_: value: !builtins.isAttrs value) settings
    )
    ++
      lib.concatMap
        (
          section:
          lib.concatLists (
            lib.mapAttrsToList (
              name: value: [ "${section} ${name}" ] ++ map (line: "  ${line}") (renderSettings value)
            ) (settings.${section} or { })
          )
        )
        [
          "target"
          "subvolume"
          "volume"
        ];
  btrbkConfig =
    name: settings:
    pkgs.writeTextFile {
      name = "btrbk-${name}.conf";
      text =
        lib.concatStringsSep "\n" (
          renderSettings (
            {
              backend = "btrfs-progs-sudo";
              stream_compress = "no";
              timestamp_format = "long";
              transaction_log = "no";
              transaction_syslog = "daemon";
              ssh_identity = cfg.sshIdentity;
              ssh_user = "btrbk";
              stream_buffer = "256m";
              stream_buffer_remote = "256m";
              lockfile = "/run/btrbk-${name}.lock";
            }
            // settings
          )
        )
        + "\n";
      checkPhase = ''
        set +e
        ${pkgs.btrbk}/bin/btrbk -c "$out" dryrun >/dev/null 2>&1
        status=$?
        set -e
        if [ "$status" = 2 ]; then
          echo 'Invalid btrbk configuration' >&2
          exit 1
        fi
      '';
    };
  btrbkService = lib.recursiveUpdate {
    unitConfig.Documentation = "man:btrbk(1)";
    path = [ "/run/wrappers" ];
    requires = [ "btrbk-setup.service" ];
    serviceConfig = {
      Type = "oneshot";
      User = "root";
      Group = "root";
      Nice = 10;
      IOSchedulingClass = "best-effort";
      TimeoutStartSec = "infinity";
    };
  };
  targetPreserveMin = "${toString retention.minimum_days}d";
  targetPreserve = "${toString retention.days}d ${toString retention.weeks}w ${toString retention.months}m";

  backupRunner = pkgs.writeShellApplication {
    name = "btrbk-backup-run";
    runtimeInputs = [ backupBtrbk ];
    text = ''
      ${lib.getExe backupBtrbk} -c /etc/btrbk/backup.conf snapshot
      ${lib.optionalString windowed ''
        while ! ${lib.getExe transferWindow}; do
          sleep 60
        done
      ''}
      exec ${lib.getExe backupBtrbk} --preserve-backups -c /etc/btrbk/backup.conf resume
    '';
  };

  mirrors = map (
    mirror:
    let
      name = "mirror-${mirror.source}-${mirror.pool}-to-${mirror.target}";
      sourcePath = mkBackupPath mirror.source mirror.pool;
    in
    mirror
    // {
      inherit name;
      sourcePaths = map sourcePath mirror.subvolumes;
      runner = pkgs.writeShellApplication {
        name = "btrbk-${name}-run";
        text = ''
          ${lib.concatMapStringsSep "\n" (subvolume: ''
            (
              exec 9<${replicaLock (sourcePath subvolume)}
              ${pkgs.util-linux}/bin/flock --shared 9
              ${lib.escapeShellArgs [
                (lib.getExe backupBtrbk)
                "--preserve-backups"
                "-c"
                "/etc/btrbk/${name}.conf"
                "archive"
                (sourcePath subvolume)
                (mkTargetUrl mirror.source mirror.pool subvolume mirror.target)
              ]}
            )
          '') mirror.subvolumes}
        '';
      };
    }
  ) (builtins.filter (mirror: mirror.relay == hostName) cfg.mirrors);

  receivers = lib.mapAttrs (
    senderName: senderTransfers:
    let
      receiveWindows = builtins.filter (window: window != null) [
        transferWindow
        (windowOf senderName)
      ];
      receiveWindow = pkgs.writeShellApplication {
        name = "btrbk-receive-window-from-${senderName}";
        text = lib.concatMapStringsSep "\n" lib.getExe receiveWindows;
      };
      senderPaths = lib.unique (map transferPath senderTransfers);
      receiverConfig = pkgs.writeText "btrbk-receiver-${senderName}.json" (
        builtins.toJSON {
          directories = senderPaths;
          root = backupRoot;
          staging = receiverStaging;
          command_lock = senderLock senderName "command";
          receive_lock = senderLock senderName "receive";
          directory_locks = lib.genAttrs senderPaths replicaLock;
          limits = receiveLimits;
          transfer_window = if receiveWindows != [ ] then lib.getExe receiveWindow else null;
          btrfs = "${pkgs.btrfs-progs}/bin/btrfs";
          systemd_run = "${pkgs.systemd}/bin/systemd-run";
        }
      );
      receive = pkgs.writeShellApplication {
        name = "btrbk-confined-receive-from-${senderName}";
        text = ''
          exec ${backupTools}/bin/backup-confined-receive \
            --config ${receiverConfig} -- "$@"
        '';
      };
      info = pkgs.writeShellApplication {
        name = "btrbk-info-from-${senderName}";
        text = ''
          exec ${backupTools}/bin/backup-info \
            --config ${receiverConfig} -- "$@"
        '';
      };
    in
    {
      inherit receive info;
      command = pkgs.writeShellApplication {
        name = "btrbk-receive-from-${senderName}";
        text = ''
          if ! ${pkgs.util-linux}/bin/mountpoint --quiet ${lib.escapeShellArg backupRoot}; then
            printf 'Backup target is not mounted: ${backupRoot}\n' >&2
            exit 75
          fi

          export PATH=${receiverPath}
          exec \
            ${pkgs.util-linux}/bin/ionice -t -c 2 \
            ${pkgs.coreutils}/bin/nice -n 10 \
            ${backupTools}/bin/backup-ssh-filter \
            --config ${receiverConfig} \
            --sudo /run/wrappers/bin/sudo \
            --receive ${lib.getExe receive} \
            --buffer ${lib.getExe pkgs.mbuffer} \
            --limiter ${pkgs.util-linux}/bin/prlimit \
            ${lib.optionalString windowed "--window ${lib.getExe transferWindow}"} \
            --info ${lib.getExe info}
        '';
      };
    }
  ) transfersBySender;
  receiverDirectories = lib.unique (map transferPath incomingTransfers);
  receiverPoolDirectories = lib.unique (map builtins.dirOf receiverDirectories);
  receiverSourceDirectories = lib.unique (map builtins.dirOf receiverPoolDirectories);
  retentionConfig = pkgs.writeText "btrbk-retention.json" (
    builtins.toJSON {
      root = backupRoot;
      directory_locks = lib.genAttrs receiverDirectories replicaLock;
      directories = receiverDirectories;
      inherit retention;
    }
  );
in
{
  options.services.btrfs-backup =
    let
      inherit (lib) mkOption types;
      intOption =
        type: default: description:
        mkOption { inherit type default description; };
    in
    {
      enable = lib.mkEnableOption "scheduled btrbk backups and the confined receivers on this host";
      package = mkOption {
        type = types.package;
        default = pkgs.callPackage ./package.nix { };
        defaultText = lib.literalMD "the tools built from this flake";
        description = "The backup tools: the SSH filter, confined receive, metadata helper, window gate and retention.";
      };
      hostName = mkOption {
        type = types.str;
        default = config.networking.hostName;
        defaultText = lib.literalExpression "config.networking.hostName";
        description = "This host's name in `hosts`, `targets` and `mirrors`.";
      };
      onCalendar = mkOption {
        type = types.str;
        description = "When the local snapshot and send run starts, as a systemd calendar event.";
      };
      pools = mkOption {
        type = types.attrsOf (
          types.submodule {
            options = {
              name = mkOption {
                type = types.str;
                description = "The pool's name in `targets` and on the receivers.";
              };
              subvolumes = mkOption {
                type = types.attrsOf types.str;
                default = { };
                description = "Subvolumes relative to the mount point, mapped to their snapshot names.";
              };
              statefulContainers = mkOption {
                type = types.listOf types.str;
                default = [ ];
                description = ''
                  Guests whose state subvolumes, `containers/<name>` under the pool, are
                  backed up as well, with the snapshot name `container-<name>`.
                '';
              };
            };
          }
        );
        default = { };
        description = "Btrfs pools to snapshot, keyed by mount point.";
      };

      backupRoot = mkOption {
        type = types.str;
        default = "/var/lib/btrfs-backups";
        description = "Where a receiver keeps replicas, as `<source>/<pool>/<subvolume>`. Must be a mounted Btrfs file system.";
      };
      sshPort = mkOption {
        type = types.port;
        default = 22;
        description = "The port senders reach receivers' sshd on.";
      };
      sshIdentity = mkOption {
        type = types.str;
        default = "/etc/ssh/ssh_host_ed25519_key";
        description = "The private key this host sends with. Receivers know it as the host's `publicKey`.";
      };
      hosts = mkOption {
        type = types.attrsOf (
          types.submodule {
            options = {
              address = mkOption {
                type = types.str;
                description = "Where senders reach the host.";
              };
              publicKey = mkOption {
                type = types.str;
                description = "The public half of the host's `sshIdentity`.";
              };
            };
          }
        );
        default = { };
        description = "Every host that sends or receives, by name. Shared by the whole fleet.";
      };
      targets = mkOption {
        type = types.attrsOf (types.attrsOf (types.attrsOf (types.listOf types.str)));
        default = { };
        example = lib.literalExpression ''{ alpha.nixos.persist = [ "beta" ]; }'';
        description = ''
          Source host, then pool, then snapshot name, to the hosts that receive it.
          Shared by the whole fleet; a host's own entry must match its `pools`.
        '';
      };
      mirrors = mkOption {
        type = types.listOf (
          types.submodule {
            options = {
              source = mkOption {
                type = types.str;
                description = "The host whose replicas are mirrored.";
              };
              relay = mkOption {
                type = types.str;
                description = "The host that holds them and sends them on.";
              };
              target = mkOption {
                type = types.str;
                description = "The host that receives them.";
              };
              pool = mkOption {
                type = types.str;
                description = "The source's pool.";
              };
              subvolumes = mkOption {
                type = types.listOf types.str;
                description = "Snapshot names in that pool.";
              };
              onCalendar = mkOption {
                type = types.str;
                description = "When the relay sends them, as a systemd calendar event.";
              };
            };
          }
        );
        default = [ ];
        description = "Replicas a relay forwards to another receiver. Shared by the whole fleet.";
      };
      transferWindows = mkOption {
        type = types.attrsOf types.package;
        default = { };
        description = ''
          Per host, a program that exits 0 while that host may transfer. Sends from
          and receives to the host pause, even mid-stream, while it is closed.
        '';
      };
      retention = {
        minimumDays = intOption types.ints.unsigned 2 "Days every replica is kept regardless.";
        days = intOption types.ints.unsigned 14 "Daily replicas kept.";
        weeks = intOption types.ints.unsigned 8 "Weekly replicas kept.";
        months = intOption types.ints.unsigned 12 "Monthly replicas kept.";
      };
      receiveLimits = {
        memoryBytes = intOption types.ints.positive (1024 * 1024 * 1024) "Memory one receive may use.";
        # Count Go runtime threads as well as btrfs and transfer-window processes.
        tasks = intOption types.ints.positive 64 "Tasks one receive may run.";
        wallSeconds = intOption types.ints.positive (
          30 * 24 * 60 * 60
        ) "Longest a receive may take, paused time included.";
        activeSeconds = intOption types.ints.positive (
          7 * 24 * 60 * 60
        ) "Longest a receive may transfer, paused time excluded.";
        idleSeconds = intOption types.ints.positive (15 * 60) "Longest a receive may go without data.";
      };
    };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = config.services.btrbk.instances == { } && config.services.btrbk.sshAccess == [ ];
        message = "Confined backup receivers cannot use the upstream btrbk module's unrestricted privileges.";
      }
      {
        assertion = builtins.length localPools == builtins.length (builtins.attrValues volumePools);
        message = "Btrbk pool names must be unique per volume on ${hostName}.";
      }
      {
        assertion = sortStrings localPools == builtins.attrNames hostTargets;
        message = "Configured btrbk pools do not match services.btrfs-backup.targets.${hostName}.";
      }
    ]
    ++ map (pool: {
      assertion =
        sortStrings (configuredSubvolumeNames.${pool} or [ ]) == builtins.attrNames hostTargets.${pool};
      message = "Configured btrbk snapshot names do not match services.btrfs-backup.targets.${hostName}.${pool}.";
    }) (builtins.attrNames hostTargets);

    programs.ssh.knownHosts = lib.mapAttrs' (
      name: host:
      lib.nameValuePair "btrbk-${name}" {
        hostNames = [ "[${host.address}]:${toString sshPort}" ];
        inherit (host) publicKey;
      }
    ) hosts;

    environment.systemPackages = [
      backupBtrbk
      pkgs.mbuffer
    ];

    environment.etc = {
      "btrbk/backup.conf".source = btrbkConfig "backup" {
        snapshot_preserve_min = "2d";
        snapshot_preserve = "7d";
        target_preserve_min = targetPreserveMin;
        target_preserve = targetPreserve;
        volume = volumes;
      };
    }
    // lib.listToAttrs (
      map (
        mirror:
        lib.nameValuePair "btrbk/${mirror.name}.conf" {
          source = btrbkConfig mirror.name {
            archive_preserve_min = targetPreserveMin;
            archive_preserve = targetPreserve;
          };
        }
      ) mirrors
    );

    users.users.btrbk = {
      isSystemUser = true;
      group = "btrbk";
      home = "/var/lib/btrbk";
      shell = pkgs.bash;
      openssh.authorizedKeys.keys = lib.mapAttrsToList (
        senderName: receiver:
        ''restrict,command="${lib.getExe receiver.command}" ${hosts.${senderName}.publicKey}''
      ) receivers;
    };
    users.groups.btrbk = { };

    security.sudo.extraRules = lib.mapAttrsToList (_: receiver: {
      users = [ "btrbk" ];
      commands = [
        {
          command = lib.getExe receiver.receive;
          options = [ "NOPASSWD" ];
        }
        {
          command = lib.getExe receiver.info;
          options = [ "NOPASSWD" ];
        }
      ];
    }) receivers;

    systemd.services = {
      btrbk-setup = {
        description = "Prepare backup storage and shared transfer state";
        wantedBy = [ "multi-user.target" ];
        before = [ "sshd.service" ];
        unitConfig.RequiresMountsFor = [
          backupRoot
          "/var/lib/btrbk"
        ]
        ++ builtins.attrNames volumes;
        preStart = ''
          ${pkgs.coreutils}/bin/install -d -m 0750 -o btrbk -g btrbk /var/lib/btrbk
          ${pkgs.coreutils}/bin/install -d -m 0750 -o root -g btrbk ${
            lib.escapeShellArgs (
              [ backupRoot ] ++ receiverSourceDirectories ++ receiverPoolDirectories ++ receiverDirectories
            )
          }
          ${pkgs.coreutils}/bin/install -d -m 0700 -o root -g root ${lib.escapeShellArg receiverStaging}
          ${pkgs.coreutils}/bin/install -d -m 0750 -o root -g btrbk ${receiverRuntime}
          ${lib.concatMapStringsSep "\n"
            (lock: ''
              ${pkgs.coreutils}/bin/touch ${lock}
              ${pkgs.coreutils}/bin/chown root:btrbk ${lock}
              ${pkgs.coreutils}/bin/chmod 0640 ${lock}
            '')
            (
              map replicaLock receiverDirectories
              ++ lib.concatMap (sender: [
                (senderLock sender "command")
                (senderLock sender "receive")
              ]) (builtins.attrNames transfersBySender)
            )
          }
          ${lib.concatStringsSep "\n" (
            lib.mapAttrsToList (mountPoint: volume: ''
              ${pkgs.coreutils}/bin/install -d -m 0750 -o root -g root ${lib.escapeShellArg "${mountPoint}/${volume.snapshot_dir}"}
            '') volumes
          )}
        '';
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          ExecStart = "${pkgs.coreutils}/bin/true";
        };
      };
      sshd.wants = [ "btrbk-setup.service" ];
      btrbk-retention = {
        description = "Prune expired backup replicas on the receiver";
        requires = [ "btrbk-setup.service" ];
        after = [ "btrbk-setup.service" ];
        unitConfig.RequiresMountsFor = [ backupRoot ];
        serviceConfig = {
          Type = "oneshot";
          ExecStart = "${backupTools}/bin/backup-retention --config ${retentionConfig} --apply";
          Nice = 10;
          IOSchedulingClass = "idle";
        };
      };
      btrbk-backup = btrbkService {
        after = [ "btrbk-setup.service" ];
        unitConfig.RequiresMountsFor = builtins.attrNames volumes;
        serviceConfig.ExecStart = lib.getExe backupRunner;
      };
    }
    // lib.listToAttrs (
      map (
        mirror:
        lib.nameValuePair "btrbk-${mirror.name}" (btrbkService {
          description = "Mirror ${mirror.source}/${mirror.pool} backups to ${mirror.target}";
          after = [
            "btrbk-setup.service"
            "network-online.target"
          ];
          wants = [ "network-online.target" ];
          unitConfig.RequiresMountsFor = mirror.sourcePaths;
          serviceConfig.ExecStart = lib.getExe mirror.runner;
        })
      ) mirrors
    );

    systemd.timers = {
      btrbk-retention = {
        description = "Schedule receiver-controlled backup retention";
        wantedBy = [ "timers.target" ];
        timerConfig = {
          OnCalendar = "*-*-* 12:00:00";
          Persistent = true;
          RandomizedDelaySec = "30min";
        };
      };
      btrbk-backup = {
        description = "Run the scheduled btrbk backup";
        wantedBy = [ "timers.target" ];
        timerConfig = {
          OnCalendar = cfg.onCalendar;
          Persistent = true;
          AccuracySec = "5min";
        };
      };
    }
    // lib.listToAttrs (
      map (
        mirror:
        lib.nameValuePair "btrbk-${mirror.name}" {
          description = "Schedule ${mirror.source}/${mirror.pool} backup mirroring to ${mirror.target}";
          wantedBy = [ "timers.target" ];
          timerConfig = {
            OnCalendar = mirror.onCalendar;
            AccuracySec = "10min";
            Persistent = true;
          };
        }
      ) mirrors
    );
  };
}
