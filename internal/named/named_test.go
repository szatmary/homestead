package named_test

import (
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/named"
)

func TestPick(t *testing.T) {
	folders := []*pb.NetworkFolder{
		{Id: "id-media", Name: "media"},
		{Id: "id-a", Name: "twin"},
		{Id: "id-b", Name: "twin"},
		{Id: "id-odd", Name: "id-media"},
	}
	// An ID comes before a name.
	for by, want := range map[string]string{"media": "id-media", "id-media": "id-media", "id-b": "id-b"} {
		if f, err := named.Pick("network folder", folders, by); err != nil || f.GetId() != want {
			t.Errorf("Pick(%q) = %v, %v; want %s", by, f, err, want)
		}
	}
	for by, want := range map[string]string{
		"x":    `no network folder is called "x": there are media, twin, twin, id-media`,
		"twin": `2 network folders are called "twin": give the ID of one, of id-a, id-b`,
	} {
		if _, err := named.Pick("network folder", folders, by); err == nil || err.Error() != want {
			t.Errorf("Pick(%q) = %v, want %s", by, err, want)
		}
	}
	if _, err := named.Pick("network folder", folders[:0], "x"); err == nil || err.Error() != `no network folder is called "x": there are none` {
		t.Errorf("Pick of none = %v", err)
	}
}
