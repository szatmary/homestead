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

// A revoke takes the account's entry out of an ACL, or leaves it search
// alone, and keeps every other: the mask narrows to the union of the named
// entries left and the owning group's; with none left, there is no mask,
// and the ACL is what mode bits say.
func TestACLWithout(t *testing.T) {
	acl := posixACL{
		{tag: tagUserObj, perm: 7, id: undefinedID},
		{tag: tagUser, perm: 7, id: 999},
		{tag: tagUser, perm: 4, id: 1500},
		{tag: tagGroupObj, perm: 4, id: undefinedID},
		{tag: tagMask, perm: 7, id: undefinedID},
		{tag: tagOther, perm: 4, id: undefinedID},
	}
	want := posixACL{acl[0], acl[2], acl[3], {tag: tagMask, perm: 4, id: undefinedID}, acl[5]}
	if got := acl.limited(userEntry(999, 0)); !slices.Equal(got, want) {
		t.Errorf("limited to none = %v, want %v", got, want)
	}
	if got, want := want.limited(userEntry(1500, 0)), (posixACL{acl[0], acl[3], acl[5]}); !slices.Equal(got, want) {
		t.Errorf("limited to 0, the last named entry = %v, want %v", got, want)
	}
	search := posixACL{acl[0], {tag: tagUser, perm: 1, id: 999}, acl[2], acl[3], {tag: tagMask, perm: 5, id: undefinedID}, acl[5]}
	if got := acl.limited(userEntry(999, 1)); !slices.Equal(got, search) {
		t.Errorf("limited to search = %v, want %v: search alone, the mask narrowed to it", got, search)
	}
}

// A revoke never widens anyone's access: the mask, which a chmod since the
// grant may have narrowed, only narrows; with no named entry left, the
// owning group keeps no more than the mask let it have.
func TestACLWithoutNeverWidens(t *testing.T) {
	const account, other = 999, 1500
	for _, c := range []struct {
		name      string
		acl, want posixACL
	}{
		{
			name: "a file made 0600 since the grant, with another account's entry",
			acl: posixACL{
				{tag: tagUserObj, perm: 6, id: undefinedID},
				{tag: tagUser, perm: 6, id: account},
				{tag: tagUser, perm: 7, id: other},
				{tag: tagGroupObj, perm: 0, id: undefinedID},
				{tag: tagMask, perm: 0, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
			want: posixACL{
				{tag: tagUserObj, perm: 6, id: undefinedID},
				{tag: tagUser, perm: 7, id: other},
				{tag: tagGroupObj, perm: 0, id: undefinedID},
				{tag: tagMask, perm: 0, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
		},
		{
			name: "a folder made 0750 since the grant",
			acl: posixACL{
				{tag: tagUserObj, perm: 7, id: undefinedID},
				{tag: tagUser, perm: 7, id: account},
				{tag: tagGroupObj, perm: 7, id: undefinedID},
				{tag: tagMask, perm: 5, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
			want: posixACL{
				{tag: tagUserObj, perm: 7, id: undefinedID},
				{tag: tagGroupObj, perm: 5, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
		},
		{
			name: "a file whose mask keeps another account's entry from all it names",
			acl: posixACL{
				{tag: tagUserObj, perm: 6, id: undefinedID},
				{tag: tagUser, perm: 6, id: account},
				{tag: tagUser, perm: 7, id: other},
				{tag: tagGroupObj, perm: 4, id: undefinedID},
				{tag: tagMask, perm: 6, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
			want: posixACL{
				{tag: tagUserObj, perm: 6, id: undefinedID},
				{tag: tagUser, perm: 7, id: other},
				{tag: tagGroupObj, perm: 4, id: undefinedID},
				{tag: tagMask, perm: 6, id: undefinedID},
				{tag: tagOther, perm: 0, id: undefinedID},
			},
		},
	} {
		if got := c.acl.limited(userEntry(account, 0)); !slices.Equal(got, c.want) {
			t.Errorf("%s: limited to none = %v, want %v", c.name, got, c.want)
		}
	}
}

// What isn't an ACL Linux writes is an error, not a guess.
func TestParseACLRefusesBadBytes(t *testing.T) {
	good := minimalACL(0o755).encode()
	outOfOrder := posixACL{{tag: tagOther, id: undefinedID}, {tag: tagUserObj, id: undefinedID}}.encode()
	badTag := append(slices.Clone(good), 0x40, 0, 0, 0, 0, 0, 0, 0)
	noMask := posixACL{minimalACL(0o755)[0], userEntry(1001, 7), minimalACL(0o755)[1], minimalACL(0o755)[2]}.encode()
	for name, b := range map[string][]byte{
		"empty":        nil,
		"cut":          good[:len(good)-3],
		"version 1":    append([]byte{1, 0, 0, 0}, good[4:]...),
		"out of order": outOfOrder,
		"unknown tag":  badTag,
		"no mask":      noMask,
	} {
		if acl, err := parseACL(b); err == nil {
			t.Errorf("parseACL(%s) = %v, want an error", name, acl)
		}
	}
}
