// Package api serves the cluster's public API (spec §15), as
// proto/homestead/v1/public.proto defines it: what browsers, the
// command-line tool and scripts call, on every node's one port.
//
// Every call is served behind Forwarder, which sends what this node cannot
// serve to the leader, and behind two Connect interceptors: errorCodes, which
// gives each error its code, and newInterceptor, which lets a call through
// only if its caller has the access its policy states (Policies).
//
// The files split it by responsibility:
//   - api.go: what the API needs of its node, and Mount, which serves it;
//   - policy.go: what each call needs of its caller, and whether it writes;
//   - interceptor.go: authenticating callers, and the codes of errors;
//   - forward.go: forwarding to the leader, and the caller's address;
//   - inprocess.go: calling the API in this process, as a request's caller;
//   - mcp.go: serving MCP, whose tools call the API so;
//   - setup.go, authsvc.go, tokens.go, sshkeys.go, settings.go, cluster.go, nodes.go, secrets.go,
//     networkfolders.go, images.go, recipes.go, workloads.go: one service each;
//   - imageupdates.go: the changes of the containers' images, which the leader
//     runs, and imagechecks.go: the checks for newer ones;
//   - updates.go: the update of Homestead itself, updatestatus.go: what is said
//     of it, and updaterun.go: how the
//     leader takes the cluster through it, node by node;
//   - secretusers.go: what uses a secret, so that none in use is deleted;
//   - view.go: the cluster as a node sees it, which NodesService reports;
//   - watch.go: NodesService.Watch, and the events between two views;
//     and how every Watch waits for its next look at its view;
//   - logs.go: WorkloadsService.Logs, which merges the logs of a container's
//     nodes;
//   - convert.go: a node's facts and usage, as the API's messages.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/store"
)

// Node is the node the API runs on, as daemon.Core gives it; declared here
// because the daemon mounts the API, and so cannot be imported by it.
//
// Its handlers run only where Forwarder serves a call: on a node that holds a
// store (HoldsStore), and for a call that writes, on the leader. The node drains
// every call before a change of its role releases its store, so a handler may
// use Store for as long as its call lasts, and no longer.
type Node interface {
	Cluster
	ID() uuid.UUID
	// Leader returns the node that leads, as this node sees it; ok is false
	// when no node is eligible.
	Leader() (id uuid.UUID, ok bool)
	// Eligible reports whether this node may lead now.
	Eligible() bool
	Clock() clock.Clock
	// ClusterFingerprint is the SHA-256 of the cluster CA certificate, in
	// hex.
	ClusterFingerprint() string
	CACertificates() (caPEM, webCAPEM []byte)
	Store() *store.Store
	Table() *membership.Table
	// CheckLeading returns nil if this node leads, and otherwise the error a
	// write gives: Errors.NotLeader or NoLeader.
	CheckLeading() error
	// Write and Delete write a record of any kind but a node record, only if
	// it passes records.Check and this node leads.
	Write(k store.Key, value []byte) error
	Delete(k store.Key) error
	// WriteIf writes as Write does, only if cond returns nil for the live
	// record at k (ok false: none): cond runs under the node's write lock, so
	// no write comes between its read and the write. Its error is returned as
	// it is, and nothing is written. It returns the stamp the record was
	// written with, which is the record's version.
	WriteIf(k store.Key, value []byte, cond func(current store.Record, ok bool) error) (hlc.Stamp, error)
	// DeleteIf deletes as Delete does, only if cond returns nil, as WriteIf
	// does.
	DeleteIf(k store.Key, cond func(current store.Record, ok bool) error) error
	// WriteRecords writes the records next returns, values and deletions, in
	// one write: all of them or none, each only if it passes records.Check,
	// and none a node record. next runs under the node's write lock, with
	// the store, as WriteIf's cond does; its error is returned as it is, and
	// nothing is written. It returns the stamp of each record, in order.
	WriteRecords(next func(*store.Store) ([]store.Record, error)) ([]hlc.Stamp, error)
	// Stamp returns a new stamp, later than that of every record in the
	// store. WriteRecords' next may call it.
	Stamp() hlc.Stamp
	// StoreSecretValue seals value as the new value of the container's
	// secret name, puts it in the KV under a new value ID, and returns the
	// secret record that names it, for the caller to write once it
	// returns: a record never names a value the KV lacks. A value the KV
	// can't take is Unavailable, "the secret store can't be reached now",
	// which the call answers as it is.
	StoreSecretValue(ctx context.Context, name string, value []byte) (store.Record, error)
	// SelfReport is this node's own report, as its heartbeats carry it: its
	// Doctor's checks, the state of each of its containers, and its devices.
	SelfReport() membership.Report
	// UpdateMember sets the name, the priority, whether it builds images,
	// or several of these, of an APPROVED
	// member, whichever is not nil, in one write. A change that breaks a
	// rule is Errors.InvalidChange, and a node that is not an APPROVED
	// member, Errors.NotApproved.
	UpdateMember(id uuid.UUID, name *string, priority *pb.Priority, builds *bool) error
	// RemoveNode records an APPROVED member as REMOVED. Any other node is
	// Errors.NotApproved. Unless force is set, the containers with Cluster folders a
	// connected node owns move off it first, or the removal is a
	// *join.NotMovedError.
	RemoveNode(id uuid.UUID, force bool) error
	// MoveCopy takes the copy of the container name off node from, which is
	// disconnected, and places it on another node (spec §5.4). Its errors
	// are the answer's, each with its code, as WorkloadsService.Move states
	// them; a node that does not lead is Errors.NotLeader or NoLeader.
	MoveCopy(ctx context.Context, name string, from uuid.UUID) error
	// WhileLeading runs work by itself, with a context that ends as this node
	// stops leading, or serving, and returns once it has begun. The node
	// waits for work to return before it releases its store. A node that does
	// not lead runs nothing, and the error is Errors.NotLeader.
	WhileLeading(work func(ctx context.Context)) error
}

// Errors are the errors of the node, the daemon's, that the API answers with
// a code of their own; given here because the API cannot import the daemon.
// Each is matched with errors.Is, and none may be nil (Mount).
type Errors struct {
	// NoLeader means no node leads, and NotLeader that this node does not,
	// as a write finds: Unavailable, for the caller to call again.
	NoLeader, NotLeader error
	// InvalidChange means a change of a member breaks a rule: it changes
	// nothing, or a name or priority it sets is invalid: InvalidArgument.
	InvalidChange error
	// NotApproved means a call that changes a member named a node that is
	// not an APPROVED member: NotFound.
	NotApproved error
	// LastEligible means a change would leave the cluster no leader-eligible
	// node: FailedPrecondition.
	LastEligible error
	// HandoffTimeout means a leader that ends its own eligibility brought no
	// peer up to date in time, and changed nothing: Aborted.
	HandoffTimeout error
	// HandoffUnconfirmed means such a leader wrote the change, but no peer
	// confirmed it in time: the call succeeds, unconfirmed.
	HandoffUnconfirmed error
}

// notLeading reports whether err is a write's on a node that doesn't lead, or
// no longer does.
func (errs Errors) notLeading(err error) bool {
	return errors.Is(err, errs.NotLeader) || errors.Is(err, errs.NoLeader)
}

// Config is what Mount serves the API with.
type Config struct {
	Node Node
	// Auth is the node's one authentication service.
	Auth *auth.Service
	// Joins decides the cluster's pending joins.
	Joins *join.Server
	// History holds the usage samples of this node and its peers.
	History *nodeinfo.History
	Errors  Errors
	// DataDir is this node's data directory. Along with the system's default
	// one, it is where a container may not mount (quadlet.Allow).
	DataDir string
	// Port is the port this node's own web page is at, which Node.address
	// names.
	Port string
	// CheckShareFolder has node check that path, a folder there, can be a
	// network folder, read only or not, and says why not in a few words:
	// NetworkFoldersService.Save's check.
	CheckShareFolder func(ctx context.Context, node uuid.UUID, path string) error
	// BrowseShareFolder has node list the folders in path, a folder there,
	// to choose a share's folder by, and says why it didn't in a few words:
	// NetworkFoldersService.Browse's answer.
	BrowseShareFolder func(ctx context.Context, node uuid.UUID, path string) (*pb.NetworkFoldersServiceBrowseResponse, error)
	// ImageFolders reads the folders an image's configuration names from its
	// registry, as registry.Client.Folders does: WorkloadsService.ImageFolders.
	ImageFolders func(ctx context.Context, image string) ([]string, error)
	// Logs has node send the logs of the container name: its last tail lines,
	// and, with follow, then an empty send, which says that those were all,
	// the new lines as they are printed, and an empty send now and then,
	// until ctx ends. send, which may keep what it is given, blocks while
	// nothing more can be taken; its error ends Logs. A node that can't be
	// reached is ErrNodeOffline, and one that has no such container,
	// NotFound; nil is the end of the logs without follow, and with it, of
	// the connection: WorkloadsService.Logs.
	Logs func(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error
	// KeptLogs reads a page of a container's kept logs, as LogService.Read
	// does: it is Unavailable, in words for the caller, while they can't be
	// reached.
	KeptLogs func(ctx context.Context, req *pb.LogReadRequest) (*pb.LogReadResponse, error)
	// OldImages has node list the images it keeps that nothing uses, but
	// those keep names, as the cluster's containers do, and RemoveOldImages
	// has it delete some of them, by ID, and returns the IDs the node has
	// no image of. Their errors are the answer's, each
	// with its code, as ImagesService.RemoveOld states them.
	OldImages       func(ctx context.Context, node uuid.UUID, keep []string) ([]*pb.OldImage, error)
	RemoveOldImages func(ctx context.Context, node uuid.UUID, keep, ids []string) (notFound []string, err error)
	// ImageUpdates runs the checks of the containers' images, and their
	// changes: ImagesService.Check, and WorkloadsService's UpdateImage and
	// GoBack. The node runs its Run beside the API.
	ImageUpdates *ImageUpdates
	// Jobs runs the cluster's scheduled jobs on the leader, and serves
	// JobsService. The node runs its Run beside the API. Mount gives it the way
	// to make a job's call in this process (setCaller).
	Jobs *Jobs
	// Updates updates Homestead itself across the cluster, on the leader, and
	// serves UpdatesService. The node runs its Run beside the API.
	Updates *Updates
	// Registry makes this node's own calls of the cluster's registry, which
	// need no login: whatever host a call's URL names, it goes to the
	// services in charge of the registry's folder. ImagesService reads and
	// deletes the images through it.
	Registry *http.Client
	// Recipes reaches the image recipes and their builds: RecipesService.
	Recipes Recipes
	// HoldsClusterName says whether this node claims the cluster's name on
	// the local network, which another cluster may hold: RecipesService.List
	// gives it in the URLs then, and this node's own name otherwise.
	HoldsClusterName func() bool
	// Version is this build of Homestead, which the MCP server says it is.
	Version string
	// Log is where a call that fails for a reason no caller is told is
	// logged, and a call that could not be forwarded to the leader.
	Log *slog.Logger
}

// maxRequestBytes is the most bytes the API reads of a request's message: a
// larger one is ResourceExhausted, as Connect answers it, and is read no
// further, which matters most on the calls anyone may make. The largest a
// caller may send is a WorkloadsService.Create or Update: a file of
// quadlet.MaxFileBytes, 64 KiB, some 70 KiB in JSON with its quotes and its
// line ends escaped (one made of control characters, which JSON escapes to
// six bytes each, may not fit), and a value of up to records.MaxSecretBytes,
// 64 KiB, for each secret it names, some 86 KiB in JSON with its base64 and
// its name. The limit is of the whole request: a file of 64 KiB fits with
// some eleven values of 64 KiB in JSON, fourteen in binary. A
// SecretsService.Set of one such value is some 86 KiB. A file over 64 KiB,
// or a value over 64 KiB, that the limit admits reaches quadlet.Check, or
// checkNewValue or checkSecretValue, which refuses it as InvalidArgument.
const maxRequestBytes = 1 << 20

// Mount serves the public API on mux, each of its services under its path,
// behind Forwarder, and MCP, whose tools call it, at MCPPath (mcpHandler). It
// panics, naming the field, if a field of cfg.Errors is
// nil: errors.Is matches a nil target only to a nil error, so the error the
// field stands for would be answered as Internal.
func Mount(mux *http.ServeMux, cfg Config) {
	cfg.Errors.mustBeSet()
	rpc := connect.NewServer(errorCodes(cfg.Errors, cfg.Log), newInterceptor(cfg.Auth))
	pbconnect.RegisterSetupServiceHandler(rpc, setupService{auth: cfg.Auth})
	pbconnect.RegisterAuthServiceHandler(rpc, authService{auth: cfg.Auth})
	pbconnect.RegisterTokenServiceHandler(rpc, tokenService{node: cfg.Node, auth: cfg.Auth})
	pbconnect.RegisterSettingsServiceHandler(rpc, settingsService{node: cfg.Node})
	pbconnect.RegisterSSHKeyServiceHandler(rpc, sshKeyService{node: cfg.Node})
	pbconnect.RegisterClusterServiceHandler(rpc, clusterService{node: cfg.Node})
	pbconnect.RegisterNodesServiceHandler(rpc, nodesService{node: cfg.Node, auth: cfg.Auth, joins: cfg.Joins, history: cfg.History, port: cfg.Port, errs: cfg.Errors})
	secrets := newRecipeSecrets(cfg.Recipes)
	pbconnect.RegisterSecretsServiceHandler(rpc, secretsService{node: cfg.Node, secrets: secrets})
	pbconnect.RegisterNetworkFoldersServiceHandler(rpc, networkFoldersService{node: cfg.Node, checkFolder: cfg.CheckShareFolder, browseFolder: cfg.BrowseShareFolder})
	images := imagesService{node: cfg.Node, registry: cfg.Registry, port: cfg.Port, recipes: cfg.Recipes, oldImages: cfg.OldImages, removeOldImages: cfg.RemoveOldImages, updates: cfg.ImageUpdates}
	workloads := workloadsService{node: cfg.Node, auth: cfg.Auth, dataDirs: nodefiles.OwnDirs(cfg.DataDir), imageFolders: cfg.ImageFolders, logs: cfg.Logs, readKept: cfg.KeptLogs, log: cfg.Log, secrets: secrets, updates: cfg.ImageUpdates}
	pbconnect.RegisterImagesServiceHandler(rpc, images)
	pbconnect.RegisterRecipesServiceHandler(rpc, recipesService{node: cfg.Node, recipes: cfg.Recipes, holdsClusterName: cfg.HoldsClusterName, images: images, workloads: workloads, secrets: secrets})
	pbconnect.RegisterWorkloadsServiceHandler(rpc, workloads)
	pbconnect.RegisterJobsServiceHandler(rpc, jobsService{node: cfg.Node, jobs: cfg.Jobs})
	pbconnect.RegisterUpdatesServiceHandler(rpc, updatesService{updates: cfg.Updates})
	services := http.NewServeMux()
	connecthttp.Mount(services, rpc, connecthttp.WithReadMaxBytes(maxRequestBytes))
	forwarded := Forwarder(cfg.Node, cfg.Log, services)
	// The job runner makes a job's call through the public API behind
	// Forwarder, as the cluster itself (newClusterCalls).
	if cfg.Jobs != nil {
		cfg.Jobs.setCaller(forwarded, cfg.Log)
	}
	all := pb.File_homestead_v1_public_proto.Services()
	for i := range all.Len() {
		mux.Handle("/"+string(all.Get(i).FullName())+"/", forwarded)
	}
	mux.Handle(MCPPath, mcpHandler(cfg.Node, cfg.Auth, cfg.Log, forwarded, newMCPServers(cfg.Version, cfg.Log)))
}

// mustBeSet panics, naming the field, if a field of errs is nil.
func (errs Errors) mustBeSet() {
	v := reflect.ValueOf(errs)
	for i := range v.NumField() {
		if v.Field(i).IsNil() {
			panic("api: Errors." + v.Type().Field(i).Name + " is nil")
		}
	}
}
