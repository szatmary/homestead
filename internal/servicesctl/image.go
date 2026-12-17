package servicesctl

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// imageRepo is the services' image, which each tag names a build of.
const imageRepo = "localhost/homestead-services"

// imageOf is the services' image of tag.
func imageOf(tag string) string { return imageRepo + ":" + tag }

// ImageTag is the tag of the image made of the binary at path: the first 16
// hex digits of the sha256 of its content. The services answer the tag of
// their own binary (Status), so the daemon tells an old build from its own.
func ImageTag(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// imageArchive returns a reader of the tar archive that the services' image
// is imported from: one file, homestead, mode 0755, owned by root, holding
// the binary at path. The archive is written as it is read, so the binary
// is never held whole in memory; closing the reader stops the writing, and
// must follow every read.
func imageArchive(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	r, w := io.Pipe()
	go func() {
		defer f.Close()
		tw := tar.NewWriter(w)
		err := tw.WriteHeader(&tar.Header{Name: "homestead", Mode: 0o755, Size: fi.Size(), Typeflag: tar.TypeReg})
		if err == nil {
			_, err = io.Copy(tw, f)
		}
		if err == nil {
			err = tw.Close()
		}
		w.CloseWithError(err) // nil closes it with io.EOF
	}()
	return r, nil
}
