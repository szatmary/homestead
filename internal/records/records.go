// Package records decodes the typed records the cluster keeps in the store,
// parses the public keys a node record carries, and checks the rules their
// contents must follow: Check, the one check of every record a node takes
// in, and CheckReplicator. It only reads; writers go through the store with
// the same encodings.
package records

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/crypto/chacha20poly1305"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Setting names. Read probation-seconds with Probation, which owns its default.
const (
	SettingProbationSeconds = "probation-seconds"
	SettingCurrentDataKey   = "current-data-key"
	// SettingGitPort is the port of git over SSH, SettingServicesPort that
	// of the services on a node's loopback address, and SettingRegistryPort
	// that of its pulls of the cluster's images: read them with Settings.
	SettingGitPort      = "git-port"
	SettingServicesPort = "services-port"
	SettingRegistryPort = "registry-port"
)

// settings is every cluster setting, by name, with the rule its value must
// follow. A setting record of any other name is refused (Check).
var settings = map[string]func(value string) error{
	SettingProbationSeconds: func(value string) error {
		_, err := parseProbation(value)
		return err
	},
	SettingCurrentDataKey: CheckDataKeyID,
	SettingGitPort:        checkPortValue,
	SettingServicesPort:   checkPortValue,
	SettingRegistryPort:   checkPortValue,
	SettingDataLevel: func(value string) error {
		_, err := parseLevel(value)
		return err
	},
}

// PortSetting is a cluster setting that names a port.
type PortSetting struct {
	Name    string // the setting's
	Default uint32 // the port while it is unset
	// Field is the setting's field of s.
	Field func(s *pb.ClusterSettings) **uint32
}

// PortSettings is every port setting.
var PortSettings = []PortSetting{
	{SettingGitPort, 7422, func(s *pb.ClusterSettings) **uint32 { return &s.GitPort }},
	{SettingServicesPort, transport.DefaultServicesPort, func(s *pb.ClusterSettings) **uint32 { return &s.ServicesPort }},
	{SettingRegistryPort, transport.DefaultRegistryPort, func(s *pb.ClusterSettings) **uint32 { return &s.RegistryPort }},
}

// CheckPort returns an error unless port is one a node can be set to listen
// on: 1024 to 65535, as the daemon is not root, and not the daemon's own.
func CheckPort(port uint32) error {
	switch {
	case port < 1024 || port > 65535:
		return fmt.Errorf("port %d; want 1024 to 65535", port)
	case port == transport.DefaultPort:
		return fmt.Errorf("port %d is the daemon's own", port)
	}
	return nil
}

// CheckPortsDiffer returns an error if two port settings of s, which has
// every one, name one port. A change is checked with it: concurrent changes
// on the two sides of a split may still merge into two that do, and then one
// of the two doesn't listen until a change sets them apart.
func CheckPortsDiffer(s *pb.ClusterSettings) error {
	named := map[uint32]string{}
	for _, p := range PortSettings {
		port := **p.Field(s)
		if other, taken := named[port]; taken {
			return fmt.Errorf("%s and %s would both be port %d", other, p.Name, port)
		}
		named[port] = p.Name
	}
	return nil
}

// checkPortValue is the rule of a port setting's value.
func checkPortValue(value string) error {
	_, err := parsePort(value)
	return err
}

// parsePort parses value, a port setting.
func parsePort(value string) (uint32, error) {
	port, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("not a port: %w", err)
	}
	return uint32(port), CheckPort(uint32(port))
}

// Settings returns every setting of the cluster that the API reads, as s
// holds it, or its default where it is unset.
func Settings(s *store.Store) (*pb.ClusterSettings, error) {
	settings := &pb.ClusterSettings{}
	for _, p := range PortSettings {
		port := p.Default
		value, ok, err := Setting(s, p.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			if port, err = parsePort(value); err != nil {
				return nil, fmt.Errorf("records: setting %q: %w", p.Name, err)
			}
		}
		*p.Field(settings) = &port
	}
	return settings, nil
}

// defaultProbation is the probation period when probation-seconds is unset.
const defaultProbation = 60 * time.Second

// maxProbationSeconds is the largest number of seconds a time.Duration holds.
const maxProbationSeconds = math.MaxInt64 / int64(time.Second)

// DataKeyIDBytes is the number of random bytes a data key's ID encodes: an ID
// is that many bytes in lowercase hex (secrets.NewDataKey).
const DataKeyIDBytes = 16

// CheckDataKeyID returns an error unless id is a data key's ID.
func CheckDataKeyID(id string) error {
	if len(id) != hex.EncodedLen(DataKeyIDBytes) || strings.Trim(id, "0123456789abcdef") != "" {
		return fmt.Errorf("%q is not a data key ID, %d lowercase hex digits", id, hex.EncodedLen(DataKeyIDBytes))
	}
	return nil
}

// ValueIDBytes is the number of random bytes a value ID encodes: an ID is
// that many bytes in lowercase hex (NewValueID). A value ID names the file
// of a container secret's value, sealed, in the KV.
const ValueIDBytes = 16

// NewValueID returns a new value ID: ValueIDBytes random bytes, in
// lowercase hex. It cannot fail: crypto/rand.Read never returns an error (a
// failing system random source crashes the program instead).
func NewValueID() string {
	var id [ValueIDBytes]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// CheckValueID returns an error unless id is a value ID (NewValueID).
func CheckValueID(id string) error {
	if len(id) != hex.EncodedLen(ValueIDBytes) || strings.Trim(id, "0123456789abcdef") != "" {
		return fmt.Errorf("%q is not a value ID, %d lowercase hex digits", id, hex.EncodedLen(ValueIDBytes))
	}
	return nil
}

// KeyWrapID is the store ID of the key-wrap record holding the data key
// dataKeyID wrapped for node: "<data_key_id>/<node_id>". It is the one place
// that builds the ID.
func KeyWrapID(dataKeyID string, node uuid.UUID) string {
	return dataKeyID + "/" + node.String()
}

// Nodes returns every live node record. A record that Check refuses is an
// error naming its key.
func Nodes(s *store.Store) ([]*pb.NodeRecord, error) {
	return checkedList(s, store.KindNode, CheckedNode)
}

// Node returns the live node record for id; ok is false if there is none. A
// record that Check refuses is an error naming it.
func Node(s *store.Store, id uuid.UUID) (*pb.NodeRecord, bool, error) {
	return checkedGet(s, store.Key{Kind: store.KindNode, ID: id.String()}, CheckedNode)
}

// checkedList returns every live record of kind in s, each decoded by
// checked, which returns it if it passes Check. The first record checked
// refuses is the error (corrupt).
func checkedList[M any](s *store.Store, kind store.Kind, checked func(store.Record) (M, error)) ([]M, error) {
	recs, err := s.List(kind)
	if err != nil {
		return nil, err
	}
	out := make([]M, len(recs))
	for i, r := range recs {
		if out[i], err = checked(r); err != nil {
			return nil, corrupt(err)
		}
	}
	return out, nil
}

// checkedGet returns the live record at k in s, decoded by checked, which
// returns it if it passes Check; ok is false if there is none. A record
// checked refuses is the error (corrupt).
func checkedGet[M any](s *store.Store, k store.Key, checked func(store.Record) (M, error)) (M, bool, error) {
	var zero M
	r, ok, err := s.Get(k)
	if err != nil || !ok {
		return zero, false, err
	}
	m, err := checked(r)
	if err != nil {
		return zero, false, corrupt(err)
	}
	return m, true, nil
}

// corrupt returns err, which says why a record read from the store fails
// to decode or to pass Check, and names it, as the error of a store that
// holds a record no node takes in: its disk is corrupt, or the record was
// written before a rule that refuses it. It wraps none of err's errors: an
// error of intake, as ErrInvalidName, means that the caller sent what the
// rule refuses, and the caller sent nothing here.
func corrupt(err error) error {
	return fmt.Errorf("records: the store holds a record that no node takes in: its disk is corrupt, or the record was written before a rule that refuses it: %v", err)
}

// checkEncodedSize returns an error, naming r, if r's value is more than
// limit bytes, the limit of its kind.
func checkEncodedSize(r store.Record, limit int) error {
	if len(r.Value) > limit {
		return fmt.Errorf("records: %s record %q is %d bytes encoded, more than the %d a %s record may hold", r.Key.Kind, r.Key.ID, len(r.Value), limit, r.Key.Kind)
	}
	return nil
}

// checkTime returns an error unless ts, the field of a record called field,
// is set and a valid time.
func checkTime(field string, ts *timestamppb.Timestamp) error {
	if ts == nil {
		return errors.New("it has no " + field)
	}
	if err := ts.CheckValid(); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// Membership is what a node record in state, with certPublicKey, says of its
// node to the peer checks (ca.MemberLookup): APPROVED is an approved member,
// whose certificates must carry that key; REMOVED is Removed, which tells the
// node it was removed; any other state, as PENDING, is NotMember. A lookup
// that finds no record passes the zero state, NODE_STATE_UNSPECIFIED, which
// is NotMember too.
func Membership(state pb.NodeState, certPublicKey []byte) ca.Membership {
	switch state {
	case pb.NodeState_NODE_STATE_APPROVED:
		return ca.Approved(certPublicKey)
	case pb.NodeState_NODE_STATE_REMOVED:
		return ca.Removed()
	}
	return ca.NotMember()
}

// Setting returns the value of the named cluster setting; ok is false if unset.
func Setting(s *store.Store, name string) (string, bool, error) {
	r, ok, err := s.Get(store.Key{Kind: store.KindSetting, ID: name})
	if err != nil || !ok {
		return "", false, err
	}
	rec, err := decodeSetting(r)
	if err != nil {
		return "", false, err
	}
	return rec.GetValue(), true, nil
}

func decodeSetting(r store.Record) (*pb.SettingRecord, error) {
	rec := &pb.SettingRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return nil, fmt.Errorf("decode setting record %q: %w", r.Key.ID, err)
	}
	return rec, nil
}

// Probation returns how long a node must run before it may lead: the
// probation-seconds setting, a positive whole number of seconds, or 60 seconds
// when the setting is unset. Any other value is an error naming the setting.
func Probation(s *store.Store) (time.Duration, error) {
	value, ok, err := Setting(s, SettingProbationSeconds)
	if err != nil {
		return 0, err
	}
	if !ok {
		return defaultProbation, nil
	}
	p, err := parseProbation(value)
	if err != nil {
		return 0, fmt.Errorf("records: setting %q: %w", SettingProbationSeconds, err)
	}
	return p, nil
}

// parseProbation parses value, a probation-seconds setting: a positive whole
// number of seconds that a time.Duration holds.
func parseProbation(value string) (time.Duration, error) {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("not a whole number of seconds: %w", err)
	}
	if seconds <= 0 || seconds > maxProbationSeconds {
		return 0, fmt.Errorf("%d seconds; want 1 to %d", seconds, maxProbationSeconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// ErrNotReplicator means a node may not send or receive store records: the
// member list has no node record of it, or records it as other than
// APPROVED, or as a worker (priority NEVER). Sealed secrets and key wraps are
// among the records, so only approved, leader-eligible members hold the
// store (spec section 13).
var ErrNotReplicator = errors.New("records: may not replicate the store")

// CheckReplicator returns nil if and only if s holds a node record of node id
// that is APPROVED, with a priority of PREFER, NORMAL or AVOID: an approved,
// leader-eligible member, with which this node may exchange store records.
// For a node that may not, the error satisfies errors.Is(err,
// ErrNotReplicator) and names the node and why. Any other error, from reading
// s or from a node record that Check refuses, does not.
func CheckReplicator(s *store.Store, id uuid.UUID) error {
	n, ok, err := Node(s, id)
	if err != nil {
		return fmt.Errorf("records: read the node record of %s: %w", id, err)
	}
	if !ok {
		return fmt.Errorf("%w: the member list has no node record of %s", ErrNotReplicator, id)
	}
	return replicatorRefusal(n)
}

// Replicators returns the node records of s that CheckReplicator accepts,
// in store order: the approved, leader-eligible members. A record that Check
// refuses is an error naming its key.
func Replicators(s *store.Store) ([]*pb.NodeRecord, error) {
	nodes, err := Nodes(s)
	if err != nil {
		return nil, err
	}
	var replicators []*pb.NodeRecord
	for _, n := range nodes {
		if IsReplicator(n) {
			replicators = append(replicators, n)
		}
	}
	return replicators, nil
}

// IsReplicator reports whether n, a node record that Check accepts, is one
// that CheckReplicator accepts: APPROVED, with a rank. A nil record is not.
func IsReplicator(n *pb.NodeRecord) bool { return replicatorRefusal(n) == nil }

// replicatorRefusal is the rule of CheckReplicator for n, a node record that
// Check accepts: nil if it is APPROVED with a rank, and otherwise an error
// that satisfies errors.Is(err, ErrNotReplicator), naming the node and why.
func replicatorRefusal(n *pb.NodeRecord) error {
	if n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return fmt.Errorf("%w: the member list records %s as %v, not APPROVED", ErrNotReplicator, n.GetId(), n.GetState())
	}
	// Check checked the priority: NEVER is the one valid priority without a
	// rank.
	if n.GetPriority() == pb.Priority_PRIORITY_NEVER {
		return fmt.Errorf("%w: the member list records %s as a worker (priority %v)", ErrNotReplicator, n.GetId(), n.GetPriority())
	}
	return nil
}

// Check returns an error, naming the record and what is wrong, unless r may
// be stored. It is the one check of every record a node takes in: every
// record it writes, and every record it receives from another node, must
// pass it, so that no node holds a record it cannot act on.
//
// A record must be sticky exactly when it is a REMOVED node record that is
// not deleted. A sticky record wins against every other version of its key
// forever (store.Wins), which only a removal may do, since removal is
// permanent; a sticky record of any other kind could never be corrected.
//
// A live record must follow the rules of its kind:
//
//   - node: its value is at most 16 KiB (maxNodeRecordBytes) and decodes,
//     and its id is the UUID of its key, in canonical form. A record with
//     removed_at is trimmed, as removal leaves it (spec §5.5): it is
//     REMOVED, its removed_at is a valid time, and it carries nothing but
//     its id, its state, removed_at, and all three of the node's public
//     keys, which refuse the machine for good, each parsing as its kind
//     (CertPublicKey, WebPublicKey, WrapPublicKey). Any other record's name,
//     the display name, is not empty, is at most 64 bytes (maxNameBytes),
//     and has no control character; its state is PENDING, APPROVED or
//     REMOVED, and its priority NEVER, PREFER, NORMAL or AVOID. A REMOVED
//     one was written before removal trimmed records, and the leader's
//     housekeeping trims it. A PENDING or APPROVED record names the
//     machine's hostname, one DNS label (ca.CheckLabel), and carries all
//     three of the node's public keys, which signing its certificates,
//     checking its peers, and wrapping the data key for it need, each
//     parsing as its kind. A PENDING record carries its join code, six
//     decimal digits, and the time it was written, pending_since, and may
//     carry the joining node's Podman check, pending_podman; an APPROVED
//     record carries none of the three.
//
//   - setting: its name is one of the cluster's settings, and its value
//     follows that setting's rule: probation-seconds as Probation reads it,
//     current-data-key a data key's ID, a port setting CheckPort's, and
//     data-level a whole number of at least 1.
//
//   - keywrap: its value decodes; its data_key_id is a data key's ID and its
//     node_id a UUID other than the nil UUID; and it is stored under the
//     KeyWrapID of the two.
//
//   - secret: its value decodes; it is stored under its name, which follows
//     CheckSecretName; it names a data key's ID; and its system field says
//     whether its name is under secretname.SystemPrefix. One of the
//     cluster's own, so named, holds its sealed value, at most
//     MaxSystemSecretBytes (ErrSecretSize), and no value ID; a container's
//     holds a value ID (CheckValueID) and no sealed value.
//
//   - token: its value is at most 1 KiB (maxTokenRecordBytes) and decodes,
//     and it is stored under its id; its name follows the rule of node
//     names; its scope is read, write or shell (ScopeRead, ScopeWrite,
//     ScopeShell); its sha256 is 32 bytes; and its created time is set, and
//     valid.
//
//   - session: its value is at most 1 KiB (maxSessionRecordBytes) and
//     decodes; its sha256 is 32 bytes, and it is stored under the lowercase
//     hex of it (SessionID); and its expires time is set, and valid.
//
//   - workload: its value is at most quadlet.MaxFileBytes plus 1 KiB
//     encoded and decodes; it is stored under its name, which follows
//     quadlet.CheckWorkloadName; its kind is container; it carries the time
//     it was created; and its file passes quadlet.Check under that name.
//     Where the container runs is the file's to say, in its [Homestead]
//     section: the record holds nothing of it apart from the file.
//
//   - assignment: its value is at most 64 KiB (maxAssignmentRecordBytes) and
//     decodes; it is stored under its name, which follows quadlet.CheckName;
//     its nodes, its unplaced nodes and its removed nodes are each a UUID,
//     its nodes none twice; each unplaced node has a reason; and each of
//     its devices is a share that devices.ShareFromProto takes.
//
//   - imagestate: its value is at most 256 KiB (maxImageStateRecordBytes)
//     and decodes; it is stored under its name, which follows
//     quadlet.CheckWorkloadName; it carries the time its container was
//     created, and an image; its change is DOWNLOADING, and then downloads
//     names a digest, or FAILED, with an error, and then downloads is empty,
//     as it is with no change; and its check has a state.
//
//   - erase: its value is at most 1 KiB (maxEraseRecordBytes) and decodes;
//     it is stored under a name that follows quadlet.CheckName.
//
//   - device: its value is at most 8 KiB (maxDeviceRecordBytes) and decodes;
//     it is a share that devices.ShareFromProto takes; and it is stored
//     under its name.
//
//   - share: its value is at most 2 KiB (maxShareRecordBytes) and decodes;
//     it is stored under a canonical UUID; its name and its folder follow
//     the rules of shares; and its node is a canonical UUID.
//
//   - sshkey: its value is at most 8 KiB (maxSSHKeyRecordBytes) and decodes;
//     its name is a token's name; its public_key is one public key, with no
//     comment or options; and it is stored under the hex SHA-256 of the key.
//
//   - job: its value is at most 16 KiB (maxJobRecordBytes) and decodes; it is
//     stored under its name, which follows CheckJobName; its schedule is cron's
//     five fields (schedule.Parse); it names a time zone and a procedure; it
//     carries the times it was created and changed; and its last run, if it has
//     one, has a result and a due time.
//
//   - update: its value is at most 256 KiB (maxUpdateRecordBytes) and decodes;
//     it is stored under "cluster"; it names a release and a state, and carries
//     the time it was started; and it holds each node once, by a canonical
//     UUID, with a state, at most one of them under way.
//
// A record of an unknown kind is refused.
func Check(r store.Record) error {
	if err := checkSticky(r); err != nil {
		return err
	}
	if r.Deleted {
		return nil
	}
	var err error
	switch r.Key.Kind {
	case store.KindNode:
		_, err = CheckedNode(r)
	case store.KindSetting:
		err = checkSetting(r)
	case store.KindKeyWrap:
		_, err = checkedKeyWrap(r)
	case store.KindSecret:
		_, err = CheckedSecret(r)
	case store.KindToken:
		_, err = checkedToken(r)
	case store.KindSession:
		_, err = checkedSession(r)
	case store.KindWorkload:
		_, err = CheckedWorkload(r)
	case store.KindAssignment:
		_, err = CheckedAssignment(r)
	case store.KindImageState:
		_, err = CheckedImageState(r)
	case store.KindErase:
		_, err = CheckedErase(r)
	case store.KindDevice:
		_, err = CheckedDevice(r)
	case store.KindShare:
		_, err = CheckedShare(r)
	case store.KindClusterFolders:
		_, err = CheckedClusterFolders(r)
	case store.KindSSHKey:
		_, err = checkedSSHKey(r)
	case store.KindJob:
		_, err = checkedJob(r)
	case store.KindUpdate:
		_, err = checkedUpdate(r)
	default:
		err = fmt.Errorf("records: %s record %q: no rules for its kind", r.Key.Kind, r.Key.ID)
	}
	return err
}

// checkSticky applies Check's rule of stickiness to r. A node record whose
// value does not decode is an error.
func checkSticky(r store.Record) error {
	removed, err := isRemovedNode(r)
	if err != nil {
		return err
	}
	switch {
	case removed && !r.Sticky:
		return fmt.Errorf("records: node record %q is REMOVED but not sticky: a removal must win against every other version", r.Key.ID)
	case !removed && r.Sticky:
		return fmt.Errorf("records: %s record %q is sticky, but only a REMOVED node record that is not deleted may be", r.Key.Kind, r.Key.ID)
	}
	return nil
}

// isRemovedNode reports whether r is a node record, not deleted, whose state
// is REMOVED.
func isRemovedNode(r store.Record) (bool, error) {
	if r.Key.Kind != store.KindNode || r.Deleted {
		return false, nil
	}
	n, err := decodeNode(r)
	if err != nil {
		return false, err
	}
	return n.GetState() == pb.NodeState_NODE_STATE_REMOVED, nil
}

func decodeNode(r store.Record) (*pb.NodeRecord, error) {
	n := &pb.NodeRecord{}
	if err := proto.Unmarshal(r.Value, n); err != nil {
		return nil, fmt.Errorf("decode node record %q: %w", r.Key.ID, err)
	}
	return n, nil
}

// The limits on a node record, which anyone on the network can make the
// leader store, by joining (spec §11): every leader-eligible node stores it,
// and sends it to its peers.
const (
	// maxNodeRecordBytes is the most bytes a node record's value may hold.
	maxNodeRecordBytes = 16 << 10
	// maxNameBytes is the most bytes a display name, of a node or of a
	// token, may hold, in UTF-8.
	maxNameBytes = 64
)

// CheckedNode decodes r, a live node record, and returns it if it passes
// Check.
func CheckedNode(r store.Record) (*pb.NodeRecord, error) {
	if err := checkEncodedSize(r, maxNodeRecordBytes); err != nil {
		return nil, err
	}
	n, err := decodeNode(r)
	if err != nil {
		return nil, err
	}
	if err := checkNode(r.Key.ID, n); err != nil {
		return nil, fmt.Errorf("records: node record %q: %w", r.Key.ID, err)
	}
	return n, nil
}

// checkNode applies Check's rules of node records to n, stored under key id.
func checkNode(id string, n *pb.NodeRecord) error {
	if _, err := ca.ParseNodeID(id); err != nil {
		return fmt.Errorf("the key: %w", err)
	}
	if n.GetId() != id {
		return fmt.Errorf("its id field %q is not the UUID of its key", n.GetId())
	}
	if n.GetRemovedAt() != nil {
		return checkTrimmed(n)
	}
	if err := CheckName(n.GetName()); err != nil {
		return err
	}
	if _, _, err := rank.PriorityValue(n.GetPriority()); err != nil {
		return err
	}
	switch n.GetState() {
	case pb.NodeState_NODE_STATE_REMOVED:
		return nil // written before removal trimmed records (checkTrimmed)
	case pb.NodeState_NODE_STATE_PENDING:
		if err := checkPendingJoin(n); err != nil {
			return err
		}
		return checkMachine(n)
	case pb.NodeState_NODE_STATE_APPROVED:
		if n.GetJoinCode() != "" || n.GetPendingSince() != nil || n.GetPendingPodman() != nil {
			return errors.New("an APPROVED record carries the join_code, pending_since or pending_podman of a pending join")
		}
		return checkMachine(n)
	}
	return fmt.Errorf("invalid state %v", n.GetState())
}

// RemovedNode returns the record of rec's node as removal leaves it, removed
// at at (spec §5.5): its ID, its three public keys, which refuse the machine
// for good, the state REMOVED, and removed_at. Its name, facts and settings
// go. A REMOVED record is written sticky (Check).
func RemovedNode(rec *pb.NodeRecord, at time.Time) *pb.NodeRecord {
	return &pb.NodeRecord{
		Id:            rec.GetId(),
		CertPublicKey: rec.GetCertPublicKey(),
		WrapPublicKey: rec.GetWrapPublicKey(),
		WebPublicKey:  rec.GetWebPublicKey(),
		State:         pb.NodeState_NODE_STATE_REMOVED,
		RemovedAt:     timestamppb.New(at),
	}
}

// checkTrimmed applies Check's rules of a trimmed record, as removal leaves
// it (spec §5.5), to n, a node record with removed_at: n is REMOVED, its
// removed_at is a valid time, and it carries nothing but its id, its three
// public keys, each parsing as its kind, its state and removed_at: it is
// what RemovedNode makes of it.
func checkTrimmed(n *pb.NodeRecord) error {
	if n.GetState() != pb.NodeState_NODE_STATE_REMOVED {
		return fmt.Errorf("it is %v, and carries removed_at, which only a REMOVED record carries", n.GetState())
	}
	if err := checkTime("removed_at", n.GetRemovedAt()); err != nil {
		return err
	}
	if !proto.Equal(n, RemovedNode(n, n.GetRemovedAt().AsTime())) {
		return errors.New("it is REMOVED, with removed_at, and carries more than removal leaves of a record: its id, its three public keys, its state and removed_at")
	}
	return checkNodeKeys(n)
}

// ErrInvalidName means a name breaks its rule: a display name, of a node or
// of a token, the rule CheckName applies, or a secret's name, the rule
// CheckSecretName applies.
var ErrInvalidName = errors.New("records: invalid name")

// CheckName applies Check's rule of display names to name, the name of a
// node record or of a token record, which decoding has found to be UTF-8: not
// empty, at most maxNameBytes bytes, and no control character. An error
// wraps ErrInvalidName, and says what is wrong.
func CheckName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: it has no name: a name may not be empty", ErrInvalidName)
	}
	if len(name) > maxNameBytes {
		return fmt.Errorf("%w: its name is %d bytes, more than the %d a name may hold", ErrInvalidName, len(name), maxNameBytes)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: its name %q holds the control character %U", ErrInvalidName, name, r)
		}
	}
	return nil
}

// joinCodeDigits is the length of a join code, joincode.Code.
const joinCodeDigits = 6

// checkPendingJoin applies Check's rules of a pending join to n, a PENDING
// record: its join code is six decimal digits, and pending_since a valid
// time.
func checkPendingJoin(n *pb.NodeRecord) error {
	if code := n.GetJoinCode(); len(code) != joinCodeDigits || strings.Trim(code, "0123456789") != "" {
		return fmt.Errorf("join_code %q is not %d decimal digits", code, joinCodeDigits)
	}
	return checkTime("pending_since", n.GetPendingSince())
}

// checkMachine returns an error, saying what is wrong, unless n names a
// machine as Check requires of a PENDING or APPROVED node record: its three
// public keys parse, each as its kind (CertPublicKey, WebPublicKey,
// WrapPublicKey), and its hostname, which its certificates name, is one DNS
// label (ca.CheckLabel).
func checkMachine(n *pb.NodeRecord) error {
	if err := checkNodeKeys(n); err != nil {
		return err
	}
	if err := ca.CheckLabel(n.GetHostname()); err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	return nil
}

// checkSetting applies Check's rules of settings to r, a live setting record.
func checkSetting(r store.Record) error {
	check, ok := settings[r.Key.ID]
	if !ok {
		return fmt.Errorf("records: setting %q is not a setting of the cluster", r.Key.ID)
	}
	rec, err := decodeSetting(r)
	if err != nil {
		return err
	}
	if err := check(rec.GetValue()); err != nil {
		return fmt.Errorf("records: setting %q: %w", r.Key.ID, err)
	}
	return nil
}

// KeyWraps returns every live key-wrap record. A record that Check refuses is
// an error naming it.
func KeyWraps(s *store.Store) ([]*pb.KeyWrapRecord, error) {
	return checkedList(s, store.KindKeyWrap, checkedKeyWrap)
}

// checkedKeyWrap decodes r, a live key-wrap record, and returns it if it
// passes Check.
func checkedKeyWrap(r store.Record) (*pb.KeyWrapRecord, error) {
	w := &pb.KeyWrapRecord{}
	if err := proto.Unmarshal(r.Value, w); err != nil {
		return nil, fmt.Errorf("decode key-wrap record %q: %w", r.Key.ID, err)
	}
	if err := checkKeyWrap(r.Key.ID, w); err != nil {
		return nil, fmt.Errorf("records: key-wrap record %q: %w", r.Key.ID, err)
	}
	return w, nil
}

// checkKeyWrap applies Check's rules of key wraps to w, stored under id.
func checkKeyWrap(id string, w *pb.KeyWrapRecord) error {
	if err := CheckDataKeyID(w.GetDataKeyId()); err != nil {
		return fmt.Errorf("data_key_id: %w", err)
	}
	node, err := uuid.Parse(w.GetNodeId())
	if err != nil {
		return fmt.Errorf("node_id %q is not a UUID: %w", w.GetNodeId(), err)
	}
	if node == uuid.Nil {
		return fmt.Errorf("node_id is the nil UUID")
	}
	if want := KeyWrapID(w.GetDataKeyId(), node); id != want {
		return fmt.Errorf("it is not stored under %q, the key-wrap ID of its data key and node", want)
	}
	return nil
}

// Version is the version of the record whose stamp is s, as the API and a
// worker's member list give it: opaque, and equal for equal stamps, so that
// a record written again has a new one.
func Version(s hlc.Stamp) string {
	return fmt.Sprintf("%d.%d.%s", s.Wall, s.Counter, s.Node)
}

// SecretKey is the store key of the secret called name.
func SecretKey(name string) store.Key { return store.Key{Kind: store.KindSecret, ID: name} }

// Secret returns the live secret record called name; ok is false if there is
// none.
func Secret(s *store.Store, name string) (*pb.SecretRecord, bool, error) {
	r, ok, err := s.Get(SecretKey(name))
	if err != nil || !ok {
		return nil, false, err
	}
	rec, err := decodeSecret(r)
	if err != nil {
		return nil, false, err
	}
	return rec, true, nil
}

// ValueIDs returns the value ID that the record of each secret of names
// holds, by name, from s: a name that no record has has none. A record that
// Check refuses is an error naming it.
func ValueIDs(s *store.Store, names []string) (map[string]string, error) {
	ids := make(map[string]string, len(names))
	read := make(map[string]bool, len(names))
	for _, name := range names {
		if read[name] {
			continue
		}
		read[name] = true
		r, ok, err := s.Get(SecretKey(name))
		if err != nil {
			return nil, fmt.Errorf("records: load the record of the secret %s: %w", name, err)
		}
		if !ok {
			continue
		}
		rec, err := CheckedSecret(r)
		if err != nil {
			return nil, err
		}
		ids[name] = rec.GetValueId()
	}
	return ids, nil
}

func decodeSecret(r store.Record) (*pb.SecretRecord, error) {
	rec := &pb.SecretRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return nil, fmt.Errorf("decode secret record %q: %w", r.Key.ID, err)
	}
	return rec, nil
}

// CheckedSecret decodes r, a live secret record, and returns it if it passes
// Check.
func CheckedSecret(r store.Record) (*pb.SecretRecord, error) {
	rec, err := decodeSecret(r)
	if err != nil {
		return nil, err
	}
	if err := checkSecret(r.Key.ID, rec); err != nil {
		return nil, fmt.Errorf("records: secret record %q: %w", r.Key.ID, err)
	}
	return rec, nil
}

// checkSecret applies Check's rules of secrets to rec, stored under id.
func checkSecret(id string, rec *pb.SecretRecord) error {
	if err := CheckSecretName(id); err != nil {
		return err
	}
	if rec.GetName() != id {
		return fmt.Errorf("its name field %q is not the name it is stored under", rec.GetName())
	}
	if err := CheckDataKeyID(rec.GetDataKeyId()); err != nil {
		return fmt.Errorf("data_key_id: %w", err)
	}
	system := strings.HasPrefix(id, secretname.SystemPrefix)
	if rec.GetSystem() != system {
		return fmt.Errorf("its system field is %t, but a secret is the cluster's own exactly when its name is under %q", rec.GetSystem(), secretname.SystemPrefix)
	}
	if !system {
		if len(rec.GetSealed()) != 0 || rec.GetValueId() == "" {
			return errors.New("it is a container's secret, which holds a value ID and no sealed value: the KV keeps its value")
		}
		if err := CheckValueID(rec.GetValueId()); err != nil {
			return fmt.Errorf("value_id: %w", err)
		}
		return nil
	}
	if len(rec.GetSealed()) == 0 || rec.GetValueId() != "" {
		return errors.New("it is one of the cluster's own secrets, which holds its sealed value and no value ID")
	}
	if n := len(rec.GetSealed()) - sealOverhead; n > MaxSystemSecretBytes {
		return fmt.Errorf("%w: it seals a value of %d bytes, more than the %d one of the cluster's own secrets may hold", ErrSecretSize, n, MaxSystemSecretBytes)
	}
	return nil
}

const (
	// MaxSecretBytes is the most bytes a container secret's value may hold,
	// whether a variable or a file takes it: the KV holds the value, and the
	// secret's record only its ID, so no record grows with it.
	MaxSecretBytes = 64 << 10
	// MaxSystemSecretBytes is the most bytes the value of one of the
	// cluster's own secrets may hold: its record holds it sealed, and the
	// cap of a node record keeps merges well under Connect's message limit.
	MaxSystemSecretBytes = 16 << 10
)

// sealOverhead is how many bytes sealing adds to a secret's value: the nonce
// and the tag of XChaCha20-Poly1305 (secrets.Seal).
const sealOverhead = chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead

// ErrSecretSize means the value one of the cluster's own secrets seals is
// more than MaxSystemSecretBytes.
var ErrSecretSize = errors.New("records: the secret's value is too large")

// CheckSecretName returns an error unless name follows the rule of secret
// names (secretname.Check), the cluster's own included. An error wraps
// ErrInvalidName, and says what is wrong.
func CheckSecretName(name string) error {
	if err := secretname.Check(name); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidName, err)
	}
	return nil
}
