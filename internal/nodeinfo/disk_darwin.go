package nodeinfo

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// ProbeDisk reports whether the volume holding dataDir is FileVault
// encrypted, as `diskutil info` says of the volume's device. (diskutil takes
// a device or a mount point, not a path inside a volume.)
func ProbeDisk(dataDir string) DiskState {
	dir, err := nearestExisting(dataDir)
	if err != nil {
		return unknownDisk("%v", err)
	}
	var fsInfo unix.Statfs_t
	if err := unix.Statfs(dir, &fsInfo); err != nil {
		return unknownDisk("statfs %s: %v", dir, err)
	}
	out, err := runCommand(context.Background(), "diskutil", "info", "-plist", unix.ByteSliceToString(fsInfo.Mntfromname[:]))
	if err != nil {
		return unknownDisk("%v", err)
	}
	state, err := parseDiskutil(out)
	if err != nil {
		return unknownDisk("%v", err)
	}
	return state
}

// parseDiskutil reads the FileVault key of the plist `diskutil info -plist`
// prints. A plist without the key is UNKNOWN; malformed XML is an error.
func parseDiskutil(plist []byte) (DiskState, error) {
	dec := xml.NewDecoder(bytes.NewReader(plist))
	afterKey := false // the last element seen was <key>FileVault</key>
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return unknownDisk("diskutil does not say whether FileVault is on"), nil
		}
		if err != nil {
			return DiskState{}, fmt.Errorf("parsing diskutil plist: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if afterKey {
			switch start.Name.Local {
			case "true":
				return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED}, nil
			case "false":
				return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}, nil
			}
			return DiskState{}, fmt.Errorf("parsing diskutil plist: FileVault is a <%s>, not a boolean", start.Name.Local)
		}
		if start.Name.Local == "key" {
			var name string
			if err := dec.DecodeElement(&name, &start); err != nil {
				return DiskState{}, fmt.Errorf("parsing diskutil plist: %w", err)
			}
			afterKey = name == "FileVault"
		}
	}
}
