package records

import (
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// maxImageStateRecordBytes is the most bytes an image-state record's value may
// hold: three times the longest image a file can name, and room for the
// record's other fields.
const maxImageStateRecordBytes = 4 * quadlet.MaxFileBytes

// ImageState is a live image-state record, with the name of the container it
// is stored under.
type ImageState struct {
	Name string
	Rec  *pb.ImageStateRecord
}

// Of reports whether i counts for w, the container it is stored under as it
// is now: the container i was written for, with the image it was written for.
func (i ImageState) Of(w Workload) bool {
	return i.Name == w.Name && i.Rec.GetCreated().AsTime().Equal(w.Created) && i.Rec.GetImage() == w.Image
}

// ImageStates returns every live image-state record, sorted by container name,
// those that don't count (Of) too. A record that Check refuses is an error
// naming it.
func ImageStates(s *store.Store) ([]ImageState, error) {
	return checkedList(s, store.KindImageState, CheckedImageState)
}

// ImageStateIn returns the one of states that counts for w, if there is one.
func ImageStateIn(states []ImageState, w Workload) (state ImageState, ok bool) {
	i := slices.IndexFunc(states, func(i ImageState) bool { return i.Of(w) })
	if i < 0 {
		return ImageState{}, false
	}
	return states[i], true
}

// KeptImages returns the images that aren't deleted while w needs them: the
// one it runs, the one it can go back to, and the one that, by states, a
// change under way downloads, which nothing runs until every node has it. The
// tag in the file of a container that an update pinned isn't one: on a node, it
// goes on naming the image from before the first update.
func KeptImages(w Workload, states []ImageState) []string {
	kept := []string{w.RunImage()}
	if previous := w.PreviousImage(); previous != "" {
		kept = append(kept, previous)
	}
	if state, ok := ImageStateIn(states, w); ok && state.Rec.GetDownloads() != "" {
		kept = append(kept, state.Rec.GetDownloads())
	}
	return kept
}

// ImageStateOf returns the image-state record in s that counts for w, or one
// that says nothing yet, for the caller to add to.
func ImageStateOf(s *store.Store, w Workload) (ImageState, error) {
	i, ok, err := checkedGet(s, imageStateKey(w.Name), CheckedImageState)
	if err != nil {
		return ImageState{}, err
	}
	if !ok || !i.Of(w) {
		i = ImageState{Name: w.Name, Rec: &pb.ImageStateRecord{Created: timestamppb.New(w.Created), Image: w.Image}}
	}
	return i, nil
}

// Record returns i as a record ready to write: its deletion once it has
// neither a change nor a check.
func (i ImageState) Record() (store.Record, error) {
	r := store.Record{Key: imageStateKey(i.Name)}
	if i.Rec.GetChange() == nil && i.Rec.GetCheck() == nil {
		r.Deleted = true
		return r, nil
	}
	var err error
	if r.Value, err = proto.Marshal(i.Rec); err != nil {
		return store.Record{}, fmt.Errorf("encode image-state record %q: %w", i.Name, err)
	}
	return r, nil
}

func imageStateKey(name string) store.Key { return store.Key{Kind: store.KindImageState, ID: name} }

// CheckedImageState decodes r, a live image-state record, and returns it if it
// passes Check.
func CheckedImageState(r store.Record) (ImageState, error) {
	if err := checkEncodedSize(r, maxImageStateRecordBytes); err != nil {
		return ImageState{}, err
	}
	rec := &pb.ImageStateRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return ImageState{}, fmt.Errorf("decode image-state record %q: %w", r.Key.ID, err)
	}
	if err := checkImageState(r.Key.ID, rec); err != nil {
		return ImageState{}, fmt.Errorf("records: image-state record %q: %w", r.Key.ID, err)
	}
	return ImageState{Name: r.Key.ID, Rec: rec}, nil
}

// checkImageState applies Check's rules of image-state records to rec, stored
// under name.
func checkImageState(name string, rec *pb.ImageStateRecord) error {
	if err := quadlet.CheckWorkloadName(name); err != nil {
		return err
	}
	if err := checkTime("created time", rec.GetCreated()); err != nil {
		return err
	}
	if rec.GetImage() == "" {
		return errors.New("it names no image")
	}
	_, downloads := registry.DigestIn(rec.GetDownloads())
	switch change := rec.GetChange(); {
	case change != nil && change.GetState() == pb.ImageChange_STATE_DOWNLOADING:
		if !downloads {
			return fmt.Errorf("it downloads %q, which names no digest", rec.GetDownloads())
		}
	case rec.GetDownloads() != "":
		return fmt.Errorf("it downloads %q, and its change isn't DOWNLOADING", rec.GetDownloads())
	case change == nil:
	case change.GetState() != pb.ImageChange_STATE_FAILED:
		return fmt.Errorf("its change is %v", change.GetState())
	case change.GetError() == "":
		return errors.New("its change failed, and it doesn't say why")
	}
	if check := rec.GetCheck(); check != nil && check.GetState() == pb.ImageCheck_STATE_UNSPECIFIED {
		return errors.New("its check has no state")
	}
	return nil
}
