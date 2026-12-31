package release

import "path/filepath"

// StageDir is the folder that a node's daemon, whose data directory is
// dataDir, stages a release in: release.json, release.json.sig, and the
// archive for its system, by their names in the release. homestead-fix
// installs the release whenever the folder holds a release.json, and leaves
// the folder as it is: the daemon writes release.json last, and removes it
// once homestead-fix has ended, or as the daemon starts after its restart.
// Until then homestead-fix does none of its other jobs.
func StageDir(dataDir string) string { return filepath.Join(dataDir, "update") }

// The most bytes that homestead-fix takes of each staged file, and of each
// program in an archive: far above what a release holds, so that no staged
// file fills root's disk.
const (
	MaxManifest = 64 << 10
	MaxArchive  = 256 << 20
	maxProgram  = 512 << 20
)
