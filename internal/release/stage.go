package release

import "path/filepath"

// StageDir is the folder that a node's daemon, whose data directory is
// dataDir, stages a release in: release.json, release.json.sig, and the
// archive for its system, by their names in the release. homestead-fix
// installs the release whenever the folder holds a release.json, and does none
// of its other jobs then. So the daemon writes release.json last. homestead-fix
// removes it as it restarts the daemon on the release, and leaves it, and the
// other files, otherwise: the daemon removes those.
func StageDir(dataDir string) string { return filepath.Join(dataDir, "update") }

// The most bytes that homestead-fix takes of each staged file, and of each
// program in an archive: far above what a release holds, so that no staged
// file fills root's disk.
const (
	MaxManifest = 64 << 10
	MaxArchive  = 256 << 20
	maxProgram  = 512 << 20
)
