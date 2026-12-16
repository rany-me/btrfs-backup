# btrfs-backup

btrbk backups between NixOS hosts over SSH, with receivers that confine what a
sender can do.

Every host snapshots its pools with btrbk on its `onCalendar` and sends them to
the hosts its `targets` name. A relay can pass replicas it holds on to another
receiver (`mirrors`). Receivers accept streams only through a forced command
confined to that sender's directories, run each receive in a transient systemd
unit with memory, task and time limits, and prune their replicas themselves.

## Use

```nix
{
  inputs.btrfs-backup.url = "github:rany-me/btrfs-backup";
  # nixosConfigurations.<host>.modules = [ inputs.btrfs-backup.nixosModules.default ];
}
```

`hosts`, `targets`, `mirrors` and `transferWindows` describe the whole fleet and
are meant to be set the same on every host; each host then sets what is its own:

```nix
services.btrfs-backup = {
  enable = true;
  onCalendar = "*-*-* 01:00:00";
  pools."/mnt/nixos" = {
    name = "nixos";
    subvolumes.persist = "persist";
  };
  hosts = {
    alpha = { address = "alpha.example"; publicKey = "ssh-ed25519 ..."; };
    beta = { address = "beta.example"; publicKey = "ssh-ed25519 ..."; };
  };
  targets = {
    alpha.nixos.persist = [ "beta" ];
    beta.nixos.persist = [ "alpha" ];
  };
};
```

A host's `pools` and its entry in `targets` must name the same pools and
snapshots; evaluation fails when they disagree. Nested subvolumes each need their
own entry. Nothing checks that a new subvolume was added to either, so data
outside these lists is not backed up. VMs should be quiesced or backed up from
inside the guest.

`backupRoot` must be a mounted Btrfs file system on every receiver. The module
cannot be combined with `services.btrbk`, whose receivers have unrestricted
privileges.

## Transfer windows

A host with an entry in `transferWindows` sends, receives and relays only while
that program exits 0. Transfers pause when the window closes, even mid-stream,
and resume when it opens: a long send can't just start inside a window, it has to
stop at the edge too, which matters where traffic outside it is billed per GB.

## btrbk

The receiver publishes a read-only snapshot of each staged receive, which sets
`parent_uuid` on a full send. Upstream btrbk rejects that, so the module runs
btrbk with [a patch](patches/btrbk-accept-published-full-receive-snapshots.patch)
that accepts it when `received_uuid` matches the stream.

## Working here

`nix develop` brings Go, `gopls` and `nil`. `nix fmt` formats Nix and Go;
`nix flake check` checks the formatting and, on Linux, builds the tools.

After a Go dependency update (`go mod tidy`), set `vendorHash` in
[package.nix](package.nix) to `lib.fakeHash`, build on Linux and copy the hash
from the mismatch error.
