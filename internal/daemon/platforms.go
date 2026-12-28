package daemon

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/registry"
)

// The leader reads the platforms that each container's image is published
// for from its registry, and places the container by them (spec §5.3). A pass
// never waits for a read (controller's ruling): it places each container by
// the list its assignment record holds, and asks for the reads that are due
// (platformReads.want). The platform reader makes them, one image at a time,
// for every container of that image at once (runPlatformReader), and hands
// each to the next pass, which writes it into the assignment records of the
// image's containers and places them by it. The passes stay the only writers
// of assignment records.

// imageReader reads an image from its registry: a *registry.Client, or a
// test's own. The placer places a container by the platforms its image is
// published for, and the form offers a new container the folders its image
// names (WorkloadsService.ImageFolders).
type imageReader interface {
	Platforms(ctx context.Context, image string) ([]registry.Platform, error)
	Folders(ctx context.Context, image string) ([]string, error)
}

const (
	// registryTimeout bounds one read of an image from its registry. The
	// platform reader makes one at a time, so a registry that does not answer
	// holds up the reads of other images no longer; it never holds up a pass.
	registryTimeout = 30 * time.Second
	// platformsRefresh is how long after a read that worked an image is read
	// again (spec §5.3).
	platformsRefresh = 24 * time.Hour
	// platformsRetry is how long after a read that failed an image is read
	// again (spec §5.3).
	platformsRetry = 10 * time.Minute
	// maxPlatformsError is the most bytes of an assignment record's
	// platforms_error: a registry's answer, which the error may hold, can be
	// any length, and the record at most 64 KiB.
	maxPlatformsError = 1 << 10
)

// platformsRead is a finished read of an image's platforms.
type platformsRead struct {
	platforms []registry.Platform
	err       error     // nil if the read worked
	tried     time.Time // when it began
}

// platformReads are the reads of image platforms that the passes have asked
// for, and that no pass has yet written: each image is wanted, being read, or
// read, and has one read at most. They are this node's only while it leads
// (forgetLeading).
type platformReads struct {
	mu      sync.Mutex
	wanted  map[string]bool
	reading string // the image being read; "" for none
	read    map[string]platformsRead
}

// want asks for a read of each of images that is not wanted, being read, or
// read already, and reports whether any image is wanted now, by this call or
// an earlier one: whether the reader has a read to make.
func (r *platformReads) want(images []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, image := range images {
		_, read := r.read[image]
		if r.wanted[image] || r.reading == image || read {
			continue
		}
		if r.wanted == nil {
			r.wanted = map[string]bool{}
		}
		r.wanted[image] = true
	}
	return len(r.wanted) > 0
}

// next takes the first wanted image, in order, as the one being read, and is
// false if none is wanted.
func (r *platformReads) next() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.wanted) == 0 {
		return "", false
	}
	image := slices.Min(slices.Collect(maps.Keys(r.wanted)))
	delete(r.wanted, image)
	r.reading = image
	return image, true
}

// finish keeps read, the read of image, for the next pass, if image is still
// the one being read: forget drops a read that is under way.
func (r *platformReads) finish(image string, read platformsRead) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reading != image {
		return
	}
	r.reading = ""
	if r.read == nil {
		r.read = map[string]platformsRead{}
	}
	r.read[image] = read
}

// finished drops the reads of each image not in inUse, as of a container
// deleted, or whose Image= changed, and returns the reads that are done, by
// image.
func (r *platformReads) finished(inUse map[string]bool) map[string]platformsRead {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.wanted, func(image string, _ bool) bool { return !inUse[image] })
	maps.DeleteFunc(r.read, func(image string, _ platformsRead) bool { return !inUse[image] })
	return maps.Clone(r.read)
}

// written drops reads, which a pass has written into the assignment records
// of their images' containers.
func (r *platformReads) written(reads map[string]platformsRead) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for image := range reads {
		delete(r.read, image)
	}
}

// forget drops every read: those wanted, the one under way, and those done.
func (r *platformReads) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wanted, r.reading, r.read = nil, "", nil
}

// wakePlatformReader tells the platform reader that a pass wants an image
// read, unless it has been told already.
func (c *Core) wakePlatformReader() { wake(c.platformReaderDue) }

// runPlatformReader makes the reads of image platforms that the passes ask
// for (readWantedPlatforms): at once, and then as a pass asks for one
// (wakePlatformReader), until ctx ends.
func (c *Core) runPlatformReader(ctx context.Context) error {
	for {
		c.readWantedPlatforms(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-c.platformReaderDue:
		}
	}
}

// readWantedPlatforms reads each image whose platforms a pass wants read, one
// at a time, while this node leads, and hands each read to the next pass
// (wakePlacer). It stops once this node does not lead, with the rest left
// wanted: a pass that finds this node not leading drops them
// (forgetLeading), and one that finds it leading, as after a loss of the lead
// that no pass saw, wakes the reader for them, since each pass wakes it while
// any image is wanted (placeAll). A read that ctx ends is no answer from the
// registry, and is handed to no pass.
func (c *Core) readWantedPlatforms(ctx context.Context) {
	for ctx.Err() == nil && c.checkLeading() == nil {
		image, ok := c.platformReads.next()
		if !ok {
			return
		}
		read := c.readPlatforms(ctx, image)
		if ctx.Err() != nil {
			return
		}
		c.platformReads.finish(image, read)
		c.wakePlacer()
	}
}

// readPlatforms reads the platforms of image, within registryTimeout.
func (c *Core) readPlatforms(ctx context.Context, image string) platformsRead {
	tried := c.cfg.Clock.Now()
	read, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	platforms, err := c.imagesOf(image).Platforms(read, image)
	return platformsRead{platforms: platforms, err: err, tried: tried}
}

// platformsDue reports whether the platforms of image are to be read at now
// for a container whose next assignment record is rec (spec §5.3): at once
// if none were tried for image, as when the container is created or its
// Image= changes; then platformsRefresh after a read that worked, and
// platformsRetry after one that failed.
func platformsDue(image string, rec *pb.AssignmentRecord, now time.Time) bool {
	if rec.GetPlatformsImage() != image || rec.GetPlatformsTried() == nil {
		return true
	}
	wait := platformsRefresh
	if rec.GetPlatformsError() != "" {
		wait = platformsRetry
	}
	return !now.Before(rec.GetPlatformsTried().AsTime().Add(wait))
}

// nextPlatforms returns the platform fields of the next assignment record of
// a container whose image is image, and whose current record is current, nil
// if none, given read, the read of image that no pass has written, if there
// is one:
//   - with none, current's, as old as they are: a container whose Image=
//     changed is placed by its old image's list until its new image's read
//     is done;
//   - a read that worked gives its list;
//   - a read that failed gives its error, and keeps current's list, if that
//     is image's: a container is placed by its image's last list while its
//     registry cannot be read, and nowhere if it never had one. The list of
//     the image a container ran before its Image= changed is no answer for
//     this one, and goes.
func nextPlatforms(image string, current *pb.AssignmentRecord, read *platformsRead) *pb.AssignmentRecord {
	if read == nil {
		return &pb.AssignmentRecord{
			Platforms:      current.GetPlatforms(),
			PlatformsImage: current.GetPlatformsImage(),
			PlatformsRead:  current.GetPlatformsRead(),
			PlatformsTried: current.GetPlatformsTried(),
			PlatformsError: current.GetPlatformsError(),
		}
	}
	rec := &pb.AssignmentRecord{PlatformsImage: image, PlatformsTried: timestamppb.New(read.tried)}
	if read.err == nil {
		for _, p := range read.platforms {
			rec.Platforms = append(rec.Platforms, &pb.Platform{Os: p.OS, Arch: p.Arch, Variant: p.Variant})
		}
		rec.PlatformsRead = timestamppb.New(read.tried)
		return rec
	}
	if current.GetPlatformsImage() == image {
		rec.Platforms, rec.PlatformsRead = current.GetPlatforms(), current.GetPlatformsRead()
	}
	rec.PlatformsError = platformsError(image, read.err)
	return rec
}

// platformsError returns the platforms_error of a read of image that failed
// with err. A registry's answer, which err may hold, can be anything, so it
// is made valid UTF-8, which a protobuf string must be, each bad sequence
// replaced by U+FFFD, and cut to at most maxPlatformsError bytes, at the
// start of a character: a record that did not marshal, or was too large,
// would stop every pass at its container.
func platformsError(image string, err error) string {
	msg := strings.ToValidUTF8(fmt.Sprintf("can't read the image's platforms from %s: %v", registry.Host(image), err), "\uFFFD")
	if len(msg) <= maxPlatformsError {
		return msg
	}
	cut := maxPlatformsError
	for !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut]
}

// platformsFrom returns the platforms of an assignment record as Place takes
// them.
func platformsFrom(ms []*pb.Platform) []registry.Platform {
	platforms := make([]registry.Platform, len(ms))
	for i, m := range ms {
		platforms[i] = registry.Platform{OS: m.GetOs(), Arch: m.GetArch(), Variant: m.GetVariant()}
	}
	return platforms
}
