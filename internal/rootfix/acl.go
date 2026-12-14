package rootfix

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// A POSIX ACL as Linux keeps it in the extended attributes
// system.posix_acl_access and system.posix_acl_default: a version, 2, then
// one entry after another, each a tag, its permissions and, for a named
// account or group, its number, all little-endian. The kernel takes an ACL
// only with its entries in order: the owner, named accounts by number, the
// owning group, named groups by number, the mask, the others.

// The extended attributes of a file's ACLs.
const (
	accessACL  = "system.posix_acl_access"
	defaultACL = "system.posix_acl_default"
)

// The tags of ACL entries, in the order the kernel takes them.
const (
	tagUserObj  = 0x01 // the file's owner
	tagUser     = 0x02 // a named account
	tagGroupObj = 0x04 // the file's group
	tagGroup    = 0x08 // a named group
	tagMask     = 0x10 // the most a named entry or the owning group gets
	tagOther    = 0x20 // everyone else
)

const (
	aclVersion   = 2          // the only version Linux writes
	undefinedID  = 0xffffffff // the number of an entry that names no one
	aclEntrySize = 8
)

// aclEntry is one entry of a POSIX ACL: who it is for, and what they may
// do, as rwx bits.
type aclEntry struct {
	tag  uint16
	perm uint16
	id   uint32 // the account's or group's number; undefinedID for the others
}

// userEntry and groupEntry are the entries for a named account and group.
func userEntry(uid uint32, perm uint16) aclEntry { return aclEntry{tag: tagUser, perm: perm, id: uid} }
func groupEntry(gid uint32, perm uint16) aclEntry {
	return aclEntry{tag: tagGroup, perm: perm, id: gid}
}

// posixACL is a POSIX ACL, its entries in the kernel's order.
type posixACL []aclEntry

// minimalACL is the ACL that mode's permission bits are: the owner's, the
// group's and the others', as a file with no ACL of its own has.
func minimalACL(mode uint32) posixACL {
	return posixACL{
		{tag: tagUserObj, perm: uint16(mode >> 6 & 7), id: undefinedID},
		{tag: tagGroupObj, perm: uint16(mode >> 3 & 7), id: undefinedID},
		{tag: tagOther, perm: uint16(mode & 7), id: undefinedID},
	}
}

// parseACL reads b, an ACL as Linux keeps it. Anything else is an error.
func parseACL(b []byte) (posixACL, error) {
	if len(b) < 4 || (len(b)-4)%aclEntrySize != 0 {
		return nil, fmt.Errorf("an ACL of %d bytes", len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != aclVersion {
		return nil, fmt.Errorf("an ACL of version %d", v)
	}
	var acl posixACL
	for b = b[4:]; len(b) > 0; b = b[aclEntrySize:] {
		e := aclEntry{tag: binary.LittleEndian.Uint16(b), perm: binary.LittleEndian.Uint16(b[2:]), id: binary.LittleEndian.Uint32(b[4:])}
		switch e.tag {
		case tagUserObj, tagUser, tagGroupObj, tagGroup, tagMask, tagOther:
		default:
			return nil, fmt.Errorf("an ACL entry with the tag %#x", e.tag)
		}
		acl = append(acl, e)
	}
	if !slices.IsSortedFunc(acl, compareEntries) {
		return nil, errors.New("an ACL out of order")
	}
	if _, named := acl.named(); named && !slices.ContainsFunc(acl, isMask) {
		return nil, errors.New("an ACL with named entries and no mask")
	}
	return acl, nil
}

// encode is a as Linux keeps it.
func (a posixACL) encode() []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclVersion)
	for _, e := range a {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// base is the entries of a for the owner, the owning group and the others.
func (a posixACL) base() posixACL {
	return slices.DeleteFunc(slices.Clone(a), func(e aclEntry) bool {
		return e.tag != tagUserObj && e.tag != tagGroupObj && e.tag != tagOther
	})
}

// with returns a with entries, named accounts' and groups', each in place
// of the entry for the same account or group, if a has one, and the rest
// of a kept; masked, so that each named entry gets all it names, as
// setfacl sets it.
func (a posixACL) with(entries ...aclEntry) posixACL {
	out := slices.Clone(a)
	for _, e := range entries {
		if i := slices.IndexFunc(out, func(o aclEntry) bool { return o.tag == e.tag && o.id == e.id }); i >= 0 {
			out[i].perm = e.perm
		} else {
			out = append(out, e)
		}
	}
	return out.masked()
}

// limited returns a with the entry for each of limits' named accounts and
// groups given no more of its rights than the limit's, or taken out for
// none, and every other entry kept, and no one's access widened: the mask,
// which a chmod since the grant may have narrowed, never grows, as
// setfacl -x's can, but narrows to what the named entries and the owning
// group's left name; with no named entry left, it goes, and the owning
// group's entry, which the group bits then are, keeps only what the mask
// let it have. An ACL with no mask has no named entry either (parseACL),
// and nothing to limit.
func (a posixACL) limited(limits ...aclEntry) posixACL {
	i := slices.IndexFunc(a, isMask)
	if i < 0 {
		return slices.Clone(a)
	}
	mask := a[i].perm
	out := slices.Clone(a)
	for _, l := range limits {
		for j := range out {
			if out[j].tag == l.tag && out[j].id == l.id {
				out[j].perm &= l.perm
			}
		}
	}
	out = slices.DeleteFunc(out, func(e aclEntry) bool {
		return e.tag == tagMask || slices.Contains(limits, aclEntry{tag: e.tag, perm: 0, id: e.id})
	})
	union, named := out.named()
	if !named {
		for j := range out {
			if out[j].tag == tagGroupObj {
				out[j].perm &= mask
			}
		}
		return out
	}
	out = append(out, aclEntry{tag: tagMask, perm: mask & union, id: undefinedID})
	slices.SortFunc(out, compareEntries)
	return out
}

// masked returns a with its mask the union of the named entries and the
// owning group's; or with no mask, if it has no named entry, as an ACL
// that mode bits alone say, whose group bits are the owning group's.
func (a posixACL) masked() posixACL {
	out := slices.DeleteFunc(slices.Clone(a), isMask)
	if union, named := out.named(); named {
		out = append(out, aclEntry{tag: tagMask, perm: union, id: undefinedID})
	}
	slices.SortFunc(out, compareEntries)
	return out
}

// named returns the union of the rights of a's named entries and its
// owning group's, which a mask lets them all have, and whether a has a
// named entry, which needs a mask.
func (a posixACL) named() (union uint16, named bool) {
	for _, e := range a {
		switch e.tag {
		case tagUser, tagGroup:
			named = true
			union |= e.perm
		case tagGroupObj:
			union |= e.perm
		}
	}
	return union, named
}

func isMask(e aclEntry) bool { return e.tag == tagMask }

// compareEntries orders ACL entries as the kernel takes them: by tag, then
// by number.
func compareEntries(a, b aclEntry) int {
	return cmp.Or(cmp.Compare(a.tag, b.tag), cmp.Compare(a.id, b.id))
}
