//go:build !linux

package storage

import (
	"errors"
	"os"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// Off Linux nothing mounts: a mount fails, saying so in a few words, and
// leaves no mount point. Its folder is made all the same.
func TestSyncOffLinuxFails(t *testing.T) {
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, localMount("/data"))
	if got.GetDetail() != "can't set up the folder for /data" {
		t.Errorf("the mount's detail is %q", got.GetDetail())
	}
	if _, err := os.Stat(nodefiles.LocalFolder(dir, "db", "/data")); err != nil {
		t.Errorf("the folder: %v; want it made", err)
	}
	if _, err := os.Lstat(nodefiles.MountPoint(testRunDir(dir), "db", "/data")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mount point is %v; want none", err)
	}
}
