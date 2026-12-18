package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/records"
)

// The KV (services/kv.go): the sealed values of the containers' secrets,
// each a file named by its value's ID in the KV's Synced folder, which the
// services in charge of it serve (KVService). A node that holds the store
// reaches them where routeToCopyInCharge says: its own services, if their
// copy of the folder is in charge; or else, over the node client, the
// daemon of the node whose copy is, which sends the call on to its
// services (intoServices). A worker never calls the KV.

// errKVNoFile is the error of a call of a file the KV doesn't hold.
var errKVNoFile = errors.New("daemon: the secret store holds no such file")

// kvAway is what a caller of the API, or of a value, is told of a call of
// the KV that can't reach it.
const kvAway = "the secret store can't be reached now"

// errKVUnavailable is wrapped by the error of a call of the KV that can't
// reach the services in charge of its folder: no copy is in charge, or the
// one in charge is on a node that can't be reached, or its services answer
// that it isn't in charge (now), as while its charge moves.
var errKVUnavailable = errors.New("daemon: " + kvAway)

// kvTimeout bounds each call of the KV, so that services in charge that
// stop answering hold up no lookup, write or sweep for longer.
const kvTimeout = 10 * time.Second

// kvClient is this node's client of the KV (see above).
type kvClient struct{ c *Core }

// kv returns this node's client of the KV.
func (c *Core) kv() kvClient { return kvClient{c: c} }

// service returns the KVService of the services in charge of the KV's
// folder, where routeToCopyInCharge says they are now, each call bounded
// by kvTimeout: an error wrapping errKVUnavailable if it says nowhere.
func (k kvClient) service() (pbconnect.KVServiceClient, error) {
	route, err := k.c.routeToCopyInCharge(records.KVName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errKVUnavailable, err)
	}
	return pbconnect.NewKVServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: route.next, Timeout: kvTimeout}, route.to("").String()))), nil
}

// Put makes the KV's file id hold sealed, and returns once it is as
// durable as a Synced write is.
func (k kvClient) Put(ctx context.Context, id string, sealed []byte) error {
	kv, err := k.service()
	if err != nil {
		return err
	}
	_, err = kv.Put(ctx, &pb.KVPutRequest{Id: id, Sealed: sealed})
	return kvFailed("put "+id, err)
}

// Get returns what the KV's file id holds: errKVNoFile if it holds none.
func (k kvClient) Get(ctx context.Context, id string) ([]byte, error) {
	kv, err := k.service()
	if err != nil {
		return nil, err
	}
	resp, err := kv.Get(ctx, &pb.KVGetRequest{Id: id})
	if err != nil {
		return nil, kvFailed("get "+id, err)
	}
	return resp.GetSealed(), nil
}

// Delete deletes the KV's file id: errKVNoFile if it holds none.
func (k kvClient) Delete(ctx context.Context, id string) error {
	kv, err := k.service()
	if err != nil {
		return err
	}
	_, err = kv.Delete(ctx, &pb.KVDeleteRequest{Id: id})
	return kvFailed("delete "+id, err)
}

// List returns the ID of every file of the KV, in order.
func (k kvClient) List(ctx context.Context) ([]string, error) {
	kv, err := k.service()
	if err != nil {
		return nil, err
	}
	resp, err := kv.List(ctx, &pb.KVListRequest{})
	if err != nil {
		return nil, kvFailed("list the files", err)
	}
	return resp.GetIds(), nil
}

// kvFailed is err, of the call of the KV that what names, as kvClient
// returns it: nil for none; errKVNoFile for NotFound; wrapping
// errKVUnavailable for a call that got no answer, as when the node of the
// services in charge, or the services, can't be reached, for one that
// timed out (DeadlineExceeded), and for Unavailable, which the services in
// charge answer while their copy isn't. Any other answer, which the KV never
// should give, as InvalidArgument for an ID this node made, is an error
// naming its code: a fault, not a wait.
func kvFailed(what string, err error) error {
	if err == nil {
		return nil
	}
	answered, ok := errors.AsType[*connect.Error](err)
	switch code := connect.CodeOf(err); {
	case code == connect.CodeNotFound:
		return fmt.Errorf("%w: %s: %w", errKVNoFile, what, err)
	case !ok, !answered.IsRemote(), code == connect.CodeUnavailable, code == connect.CodeDeadlineExceeded:
		return fmt.Errorf("%w: %s: %w", errKVUnavailable, what, err)
	default:
		return fmt.Errorf("daemon: the secret store answered %v to %s: %w", code, what, err)
	}
}
