{
  lib,
  buildGoModule,
  btrfs-progs,
}:

buildGoModule {
  pname = "btrfs-backup-tools";
  version = "unstable";
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      (lib.fileset.fileFilter (file: file.hasExt "go") ./.)
    ];
  };
  vendorHash = "sha256-6L6OcO98eRZ7ZgBOi5xzfjTHw5QLgoMThJizag5GnZ0=";
  # The tools link libbtrfsutil.
  env.CGO_ENABLED = 1;
  buildInputs = [ btrfs-progs ];
  doCheck = false;
  ldflags = [
    "-s"
    "-w"
  ];
  meta = {
    description = "Confined Btrfs backup receivers, retention, and transfer windows";
    mainProgram = "backup-retention";
    platforms = lib.platforms.linux;
  };
}
