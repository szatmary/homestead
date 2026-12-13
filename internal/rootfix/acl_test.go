package rootfix

import (
	"slices"
	"testing"
)

// An ACL reads back as it was written, in the bytes Linux keeps: a version,
// then each entry's tag, permissions and number, little-endian.
func TestACLRoundTrip(t *testing.T) {
	acl := minimalACL(0o640).with(userEntry(1001, 6))
	b := acl.encode()
	want := []byte{
		2, 0, 0, 0,
		0x01, 0, 6, 0, 0xff, 0xff, 0xff, 0xff,
		0x02, 0, 6, 0, 0xe9, 0x03, 0, 0,
		0x04, 0, 4, 0, 0xff, 0xff, 0xff, 0xff,
		0x10, 0, 6, 0, 0xff, 0xff, 0xff, 0xff,
		0x20, 0, 0, 0, 0xff, 0xff, 0xff, 0xff,
	}
	if !slices.Equal(b, want) {
		t.Fatalf("encode = % x, want % x", b, want)
	}
	got, err := parseACL(b)
	if err != nil || !slices.Equal(got, acl) {
		t.Errorf("parseACL = %v, %v; want %v", got, err, acl)
	}
}

// A file's ACL takes the named entries in place of those for the same
// account or group, keeps every other, and gets a mask that lets each
// named entry have all it names.
func TestACLWith(t *testing.T) {
	acl := posixACL{
		{tag: tagUserObj, perm: 7, id: undefinedID},
		{tag: tagUser, perm: 4, id: 1001},
		{tag: tagUser, perm: 5, id: 1500},
		{tag: tagGroupObj, perm: 5, id: undefinedID},
		{tag: tagGroup, perm: 4, id: 100},
		{tag: tagMask, perm: 5, id: undefinedID},
		{tag: tagOther, perm: 0, id: undefinedID},
	}
	got := acl.with(userEntry(1001, 7), userEntry(999, 6), groupEntry(50, 6))
	want := posixACL{
		{tag: tagUserObj, perm: 7, id: undefinedID},
		{tag: tagUser, perm: 6, id: 999},
		{tag: tagUser, perm: 7, id: 1001},
		{tag: tagUser, perm: 5, id: 1500},
		{tag: tagGroupObj, perm: 5, id: undefinedID},
		{tag: tagGroup, perm: 6, id: 50},
		{tag: tagGroup, perm: 4, id: 100},
		{tag: tagMask, perm: 7, id: undefinedID},
		{tag: tagOther, perm: 0, id: undefinedID},
	}
	if !slices.Equal(got, want) {
		t.Errorf("with = %v, want %v", got, want)
	}
	if base := acl.base(); !slices.Equal(base, posixACL{acl[0], acl[3], acl[6]}) {
		t.Errorf("base = %v", base)
	}
}

// What isn't an ACL Linux writes is an error, not a guess.
func TestParseACLRefusesBadBytes(t *testing.T) {
	good := minimalACL(0o755).encode()
	outOfOrder := posixACL{{tag: tagOther, id: undefinedID}, {tag: tagUserObj, id: undefinedID}}.encode()
	badTag := append(slices.Clone(good), 0x40, 0, 0, 0, 0, 0, 0, 0)
	for name, b := range map[string][]byte{
		"empty":        nil,
		"cut":          good[:len(good)-3],
		"version 1":    append([]byte{1, 0, 0, 0}, good[4:]...),
		"out of order": outOfOrder,
		"unknown tag":  badTag,
	} {
		if acl, err := parseACL(b); err == nil {
			t.Errorf("parseACL(%s) = %v, want an error", name, acl)
		}
	}
}
