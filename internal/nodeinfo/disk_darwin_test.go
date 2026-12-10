package nodeinfo

import (
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestParseDiskutilFileVault(t *testing.T) {
	plist := func(body string) []byte {
		return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>VolumeName</key><string>Data</string>` + body + `</dict></plist>`)
	}
	for _, tc := range []struct {
		name   string
		body   string
		want   pb.DiskEncryption
		reason string
	}{
		{"on", `<key>FileVault</key><true/>`, pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, ""},
		{"off", `<key>FileVault</key><false/>`, pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, ""},
		{"absent", `<key>Other</key><true/>`, pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "diskutil does not say whether FileVault is on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDiskutil(plist(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			wantDisk(t, got, tc.want, tc.reason)
		})
	}
	if _, err := parseDiskutil([]byte("not xml <")); err == nil {
		t.Fatal("want an error for malformed plist")
	}
}
