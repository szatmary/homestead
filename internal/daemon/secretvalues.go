package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// The values of the containers' secrets: each is sealed under the KV key
// of the data key its record names (secrets.SealValue), as a file of the
// KV named by a value ID of its own, which the secret's record names in
// place of the value. A node that holds the store writes a new value to
// the KV before the record that names it (storeSecretValue), and reads one
// through its record (SecretValue). A worker asks the node it follows
// (askSecretValue). No node keeps a value.

// errNoSecret is wrapped by the error of a lookup of a secret that no
// record has.
var errNoSecret = errors.New("daemon: no secret has that name")

// valueLost is the error of a lookup of the secret name whose record names
// a file the KV no longer holds, as a value written while no other copy was
// connected, whose copy in charge was then lost: "the value of <name> is
// lost: set it again".
func valueLost(name string) *workload.ValueLostError {
	return &workload.ValueLostError{Words: "the value of " + name + " is lost: set it again"}
}

// valueLostAnswer is lost as every lookup answers it (lookupError,
// askSecretValue): FailedPrecondition, in its words, with a SecretValueLost
// detail, which tells it from a node that holds no store (peer.proto), and
// lost as its cause, which the reconciler finds (workload.ValueLostError).
func valueLostAnswer(lost *workload.ValueLostError) *connect.Error {
	d, err := connectproto.NewErrorDetail(&pb.SecretValueLost{})
	if err != nil {
		return connect.NewError(connect.CodeInternal, "daemon: encode the SecretValueLost detail: "+err.Error()).WithCause(err)
	}
	return connect.NewError(connect.CodeFailedPrecondition, lost.Words).WithDetail(d).WithCause(lost)
}

// asValueLost returns the value lost for good that refused, a node's
// refusal of a lookup, says: FailedPrecondition with a SecretValueLost
// detail (valueLostAnswer), whose words it keeps.
func asValueLost(refused *connect.Error) (*workload.ValueLostError, bool) {
	if refused.Code() != connect.CodeFailedPrecondition {
		return nil, false
	}
	for _, d := range refused.Details() {
		if msg, err := connectproto.UnmarshalErrorDetail(d); err == nil {
			if _, ok := msg.(*pb.SecretValueLost); ok {
				return &workload.ValueLostError{Words: refused.Message()}, true
			}
		}
	}
	return nil, false
}

// storeSecretValue seals value as the new value of the container's secret
// name, under the cluster's current data key, puts it in the KV as the file
// of a new value ID, and returns the secret record that names it, for the
// caller to write once it returns: the API, for a Set, and for a
// container's Create or Update with values (api.Node.StoreSecretValue). It
// returns once the KV holds the file as durably as a Synced write is, so no
// record is written that names a value the KV lacks. A Put that fails is
// logged at Warn with its cause, and is Unavailable, kvAway, as the API
// answers it, if it can't reach the KV; Internal, naming the code, if the
// KV answers as it never should (kvFailed). A value whose record is never
// written stays in the KV until the leader's sweep deletes it
// (kvSweep.once).
func (c *Core) storeSecretValue(ctx context.Context, name string, value []byte) (store.Record, error) {
	var dk secrets.DataKey
	err := c.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		dk, err = k.Current(s)
		return err
	})
	if err != nil {
		return store.Record{}, err
	}
	valueID := records.NewValueID()
	sealed, err := secrets.SealValue(dk, name, valueID, value)
	if err != nil {
		return store.Record{}, err
	}
	if err := c.kv().Put(ctx, valueID, sealed); err != nil {
		c.cfg.Log.Warn("putting a secret's new value in the secret store failed: it is not set", "secret", name, "err", err)
		if !errors.Is(err, errKVUnavailable) {
			return store.Record{}, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		return store.Record{}, connect.NewError(connect.CodeUnavailable, kvAway).WithCause(err)
	}
	k, rec, err := secrets.ValueRecord(dk, name, valueID)
	if err != nil {
		return store.Record{}, err
	}
	return store.Record{Key: k, Value: rec}, nil
}

// SecretValue returns the value of the container's secret name, opened,
// and its value ID, as a node that holds the store reads it
// (readSecretValue): for its own lookups (secretValues), and for a worker's
// (join.Server.SecretValue). A failure is logged, once per secret until its
// error changes (logLookup), and is a Connect error, with the code and words
// that the caller, and so Podman, shows (lookupError).
func (c *Core) SecretValue(ctx context.Context, name string) ([]byte, string, error) {
	value, valueID, err := c.readSecretValue(ctx, name)
	c.secretValues.logLookup(name, err)
	if err != nil {
		return nil, "", lookupError(name, err)
	}
	return value, valueID, nil
}

// lookupError is err, the error of a lookup of the secret name
// (readSecretValue), as a Connect error, whose cause it keeps, and whose
// words hold no value: NotFound for a secret that no record has;
// FailedPrecondition for a value the KV lost (valueLostAnswer); Unavailable
// while the KV can't be reached, in kvAway's words, while this node waits
// for the data key the value is sealed under, and while it holds no store,
// as while it compacts it; Internal for any other, as an answer of the KV
// that it never should give, which names its code.
func lookupError(name string, err error) error {
	if lost, ok := errors.AsType[*workload.ValueLostError](err); ok {
		return valueLostAnswer(lost)
	}
	code, msg := connect.CodeInternal, err.Error()
	switch {
	case errors.Is(err, errNoSecret):
		code, msg = connect.CodeNotFound, "no secret is named "+name
	case errors.Is(err, errKVUnavailable):
		code, msg = connect.CodeUnavailable, kvAway
	case errors.Is(err, secrets.ErrNoKey):
		code, msg = connect.CodeUnavailable, "this node can't open the value of "+name+" yet: it waits for its data key"
	case errors.Is(err, ErrNoStore):
		code = connect.CodeUnavailable
	}
	return connect.NewError(code, msg).WithCause(err)
}

// readSecretValue is SecretValue, without the log, with its error as it
// comes: wrapping errNoSecret if no record has the name; valueLost if the KV
// holds no file of the value ID; wrapping errKVUnavailable if the KV can't be
// reached, and the KV's error naming its code if it answers what it never
// should (kvFailed); wrapping secrets.ErrNoKey if this node holds no wrap of
// the data key the record names, as a node just promoted has until its wraps
// come; and ErrNoStore while the node holds no store, as while it compacts
// it. It holds the node's role only to read the record and the key, never
// while it calls the KV.
func (c *Core) readSecretValue(ctx context.Context, name string) ([]byte, string, error) {
	var ref valueRef
	err := c.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		ref, err = valueRefOf(s, k, name)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	sealed, err := c.kv().Get(ctx, ref.valueID)
	switch {
	case errors.Is(err, errKVNoFile):
		return nil, "", valueLost(name)
	case err != nil:
		return nil, "", err
	}
	value, err := secrets.OpenValue(ref.dk, name, ref.valueID, sealed)
	if err != nil {
		return nil, "", err
	}
	return value, ref.valueID, nil
}

// valueRef is what a container secret's record names: the ID of its
// value, and the data key the value is sealed under.
type valueRef struct {
	valueID string
	dk      secrets.DataKey
}

// valueRefOf reads the record of the container's secret name from s, and
// the data key it names from k.
func valueRefOf(s *store.Store, k *secrets.Keyring, name string) (valueRef, error) {
	r, ok, err := s.Get(records.SecretKey(name))
	if err != nil {
		return valueRef{}, err
	}
	if !ok {
		return valueRef{}, fmt.Errorf("%w: %s", errNoSecret, name)
	}
	rec, err := records.CheckedSecret(r)
	if err != nil {
		return valueRef{}, err
	}
	if rec.GetSystem() {
		return valueRef{}, fmt.Errorf("daemon: %s is one of the cluster's own secrets, which no container names", name)
	}
	dk, err := k.Get(rec.GetDataKeyId())
	if err != nil {
		return valueRef{}, fmt.Errorf("daemon: open the value of %s: %w", name, err)
	}
	return valueRef{valueID: rec.GetValueId(), dk: dk}, nil
}

// secretValues looks up the values of the secrets that this node's
// containers name (workload.SecretValues), for its reconciler and its local
// socket, for the node's life, through every role change, and keeps none:
// a node that holds a store reads each from the KV (SecretValue), and a
// worker asks the node it follows (askSecretValue). It is safe to use from
// several goroutines at once.
type secretValues struct {
	c *Core
	// lookups logs the failures of SecretValue, by secret, at Error; waits,
	// at Info, the values that wait for a wrap of the data key they are
	// sealed under (logLookup).
	lookups, waits *failurelog.Log[string]
}

func newSecretValues(c *Core, log *slog.Logger) *secretValues {
	return &secretValues{
		c:       c,
		lookups: failurelog.New[string](log, slog.LevelError, "secret"),
		waits:   failurelog.New[string](log, slog.LevelInfo, "secret"),
	}
}

// logLookup logs err, the outcome of a lookup of the secret name
// (SecretValue), once until its error changes. A value that waits for a
// wrap of its data key, as a node just promoted has until its wraps come,
// is logged at Info: the wait is expected, and a wrap that does not unwrap
// is logged at Error itself (reportUnusable). A secret no record has is no
// failure, nor a lookup while the node holds no store for a moment, as
// while it compacts it: the node logs the compaction. Any other failure is
// logged at Error.
func (v *secretValues) logLookup(name string, err error) {
	switch {
	case err == nil:
		v.waits.Recovered(name, "the secret's data key came: its value opens")
		v.lookups.Recovered(name, "the secret's value can be read again")
	case errors.Is(err, errNoSecret), errors.Is(err, ErrNoStore):
	case errors.Is(err, secrets.ErrNoKey):
		v.waits.Failed(name, "a secret's value waits for its data key: the containers that name it can't start until it comes", err)
	default:
		v.lookups.Failed(name, "a secret's value can't be had: the containers that name it can't start", err)
	}
}

// Value returns the value of the secret name, and its value ID, as this
// node can have it now: read from the KV on a node that holds a store, or
// compacts it (SecretValue), which is Unavailable until the compaction is
// done; asked of the node a worker follows on a worker (askSecretValue).
// Its error is a Connect error, with the code and words that Podman shows;
// for a value lost for good, it wraps a *workload.ValueLostError.
func (v *secretValues) Value(ctx context.Context, name string) ([]byte, string, error) {
	if v.c.storeHolder() {
		return v.c.SecretValue(ctx, name)
	}
	return v.c.askSecretValue(ctx, name)
}

// askTimeout bounds a worker's lookup of a value (askSecretValue): a little
// over kvTimeout, which bounds the store node's own read of the KV, so that
// the node's answer, its refusal as the KV can't be reached among them,
// comes back before the worker gives up. A node that answers its pings, but
// never the call, holds the reconciler's pass, or Podman's start, no longer.
const askTimeout = kvTimeout + 2*time.Second

// askSecretValue asks the node this worker follows (membersSource) for the
// value of the secret name, and its value ID (PeerService.SecretValue): a
// worker holds no store, and keeps no value. The node's refusal comes back
// with its code and words; a value the KV lost, as the node's lookup answers
// it (valueLostAnswer). While the worker knows no node to ask, or the node
// doesn't answer within askTimeout, it is Unavailable. An answer that breaks
// the rules of a value is Internal, naming the node, and holds nothing of the
// answer.
func (c *Core) askSecretValue(ctx context.Context, name string) ([]byte, string, error) {
	peer, addr, ok := c.membersSource()
	if !ok {
		return nil, "", connect.NewError(connect.CodeUnavailable, "this worker knows no node to ask for the value of "+name)
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	resp, err := c.peerClient(addr).SecretValue(transport.WithPeer(ctx, peer), &pb.SecretValueRequest{Name: name})
	if refused, ok := errors.AsType[*connect.Error](err); ok && refused.IsRemote() {
		if lost, ok := asValueLost(refused); ok {
			return nil, "", valueLostAnswer(lost)
		}
		return nil, "", connect.NewError(refused.Code(), refused.Message()).WithCause(err)
	}
	if err != nil {
		return nil, "", connect.NewError(connect.CodeUnavailable, fmt.Sprintf("node %s doesn't answer: %v", peer, err)).WithCause(err)
	}
	value, valueID := resp.GetValue(), resp.GetValueId()
	if n := len(value); n == 0 || n > records.MaxSecretBytes {
		return nil, "", connect.NewError(connect.CodeInternal, fmt.Sprintf("node %s answered the value of %s with %d bytes: a value holds 1 to %d", peer, name, n, records.MaxSecretBytes))
	}
	if records.CheckValueID(valueID) != nil {
		return nil, "", connect.NewError(connect.CodeInternal, fmt.Sprintf("node %s answered the value of %s under an invalid value ID", peer, name))
	}
	return value, valueID, nil
}

// LocalSecretValue returns the value of the secret name, for `homestead
// secret-value`, which Podman runs at each start of a container that names
// it (LocalService.SecretValue), if a container in this node's list names
// it (Reconciler.NamesSecret): Unavailable while the node has no list yet,
// as just after the daemon starts; notUsedHere if no container in it names
// the secret; and otherwise as the lookup gives it (secretValues.Value).
// No error holds a value.
func (c *Core) LocalSecretValue(ctx context.Context, name string) ([]byte, error) {
	named, listed := c.reconciler.NamesSecret(name)
	switch {
	case !listed:
		return nil, connect.NewError(connect.CodeUnavailable, "no list of containers yet")
	case !named:
		return nil, notUsedHere(name)
	}
	value, _, err := c.secretValues.Value(ctx, name)
	return value, err
}

// notUsedHere is the refusal of a lookup of the secret name, which no
// container on this node names.
func notUsedHere(name string) error {
	return connect.NewError(connect.CodeNotFound, "no container on this node uses "+name)
}
