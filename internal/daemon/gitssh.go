package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/gitssh"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/transport"
)

// git over SSH, to the image recipes. Every node takes SSH connections on
// the cluster's git port (records.SettingGitPort), at the host of its own
// port's address. The node whose copy of the recipes is in
// charge (routeToCopyInCharge) terminates SSH, with the cluster's one host
// key, checks the client's key, and runs git in its services
// (RecipeService.Git). Every other node passes the connection's bytes to it
// (PeerService.GitSSH), so SSH is end to end, and a worker needs neither
// key.

// gitChunk is the most bytes of an SSH connection, or of what a git client
// sends, in one message.
const gitChunk = 32 << 10

const (
	// maxGitConnections is the most connections of git over SSH a node has
	// at a time: its own clients', and those others pass to it.
	maxGitConnections = 16
	// gitIdle is how long a connection may pass no byte either way. A git
	// client says nothing while it packs what it pushes, and the server
	// nothing while it lists what a clone gets.
	gitIdle = 10 * time.Minute
)

// errRecipesAway is what a git client is told when the services don't
// answer.
var errRecipesAway = errors.New("the recipes can't be reached now")

// gitRetry is the pause before a git port that didn't open is tried again.
const gitRetry = 10 * time.Second

// setGitPort keeps port as the cluster's git port, and has serveGit move to
// it if it changed.
func (c *Core) setGitPort(port uint32) {
	if c.gitPort.Swap(port) != port {
		wake(c.gitPortDue)
	}
}

// serveGit serves git over SSH on the cluster's git port, moving to another
// as the setting changes, until ctx ends, and returns once each connection
// has ended. Connections open outlast a move. A port that doesn't open, as
// one another program holds, is logged, once until its error changes, and
// tried again every gitRetry: the node runs on.
func (c *Core) serveGit(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var connections sync.WaitGroup
	defer connections.Wait()
	defer cancel()
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelError, "")
	var open net.Listener
	var at uint32 // the port open takes connections on
	broken := make(chan net.Listener)
	closeOpen := func() {
		if open != nil {
			_ = open.Close()
			open = nil
		}
	}
	defer closeOpen()
	for {
		var retry <-chan time.Time
		// 0 is a port not known yet: a worker has it from its first member
		// list.
		if want := c.gitPort.Load(); want != 0 && (open == nil || at != want) {
			closeOpen()
			host := ""
			if c.listenIP != nil {
				host = c.listenIP.String()
			}
			ln, err := c.cfg.Listen(net.JoinHostPort(host, strconv.FormatUint(uint64(want), 10)))
			if err != nil {
				failures.Failed(struct{}{}, "daemon: git over SSH can't listen on its port: it is tried again", err)
				retry = c.cfg.Clock.After(gitRetry)
			} else {
				failures.Recovered(struct{}{}, "daemon: git over SSH listens")
				open, at = ln, want
				connections.Go(func() { c.acceptGit(ctx, ln, &connections, broken) })
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.gitPortDue:
		case <-retry:
		case ln := <-broken:
			if ln == open {
				closeOpen()
			}
		}
	}
}

// acceptGit serves each connection ln accepts, each counted in connections,
// until ln is closed. One that fails without having been closed is sent to
// broken.
func (c *Core) acceptGit(ctx context.Context, ln net.Listener, connections *sync.WaitGroup, broken chan<- net.Listener) {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		if err != nil {
			c.cfg.Log.Error("daemon: git over SSH can't take connections: its port is opened again", "err", err)
			select {
			case broken <- ln:
			case <-ctx.Done():
			}
			return
		}
		connections.Go(func() {
			if err := c.gitConnection(ctx, conn); err != nil && ctx.Err() == nil {
				c.cfg.Log.Info("daemon: a git connection failed", "from", conn.RemoteAddr().String(), "err", err)
			}
		})
	}
}

// gitSlot takes one of the node's maxGitConnections, which release gives
// back.
func (c *Core) gitSlot() (release func(), ok bool) {
	select {
	case c.gitSlots <- struct{}{}:
		return func() { <-c.gitSlots }, true
	default:
		return nil, false
	}
}

// gitConnection serves conn here, or passes it to the node whose copy of the
// recipes is in charge, and closes it.
func (c *Core) gitConnection(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	release, ok := c.gitSlot()
	if !ok {
		return fmt.Errorf("daemon: %d git connections are open already", maxGitConnections)
	}
	defer release()
	route, err := c.routeToCopyInCharge(records.RecipesName)
	switch {
	case err != nil:
		return err
	case route.here:
		return c.serveSSH(ctx, conn)
	}
	return c.passSSH(ctx, route.owner, gitssh.IdleConn(conn, gitIdle))
}

// serveSSH serves the SSH connection conn from this node's copy of the
// recipes, which holds the store.
func (c *Core) serveSSH(ctx context.Context, conn net.Conn) error {
	h, err := c.heldOrNone()
	if err != nil {
		return err
	}
	key, err := openPrivateKey[ed25519.PrivateKey](h, secrets.SecretSSHHostKey)
	if err != nil {
		return fmt.Errorf("daemon: the SSH host key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return fmt.Errorf("daemon: the SSH host key: %w", err)
	}
	return gitssh.Serve(ctx, conn, gitssh.Config{
		HostKey: signer,
		// While no admin password is set the cluster is open, and anyone
		// may push and fetch, as to the registry.
		Authorized: func(key ssh.PublicKey) (bool, error) {
			set, err := c.auth.PasswordSet()
			if err != nil || !set {
				return !set, err
			}
			if key == nil {
				return false, nil
			}
			return records.HasSSHKey(h.store, key)
		},
		Git:  c.runGit,
		Idle: gitIdle,
	})
}

// runGit runs cmd in this node's services, over in and out, and tells the
// leader of what a push moved, saying so on errOut.
func (c *Core) runGit(ctx context.Context, cmd gitssh.Command, in io.Reader, out, errOut io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The services' client, without a limit on how long a call takes.
	client := pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(c.cfg.Services.HTTP(), c.cfg.Services.URL())))
	stream, err := client.Git(ctx)
	if err != nil {
		return c.gitFailed(cmd, err)
	}
	// sending guards the stream's sends against its closing: the copy of in
	// ends only as in does, after this returns.
	var sending sync.Mutex
	closed := false
	send := func(req *pb.RecipeServiceGitRequest) error {
		sending.Lock()
		defer sending.Unlock()
		if closed {
			return net.ErrClosed
		}
		return stream.Send(req)
	}
	defer func() {
		cancel() // ends a send under way
		sending.Lock()
		defer sending.Unlock()
		closed = true
		_ = stream.Close()
	}()
	start := &pb.GitStart{Service: cmd.Service, Name: cmd.Name, GitProtocol: cmd.Protocol}
	// A Send fails only as the call has ended, and Receive says why.
	if send(&pb.RecipeServiceGitRequest{Message: &pb.RecipeServiceGitRequest_Start{Start: start}}) == nil {
		go func() {
			err := copyMessages(in, func(data []byte) error {
				return send(&pb.RecipeServiceGitRequest{Message: &pb.RecipeServiceGitRequest_Data{Data: data}})
			})
			sending.Lock()
			defer sending.Unlock()
			if err != nil || closed {
				return
			}
			_ = stream.CloseSend()
		}()
	}
	for {
		resp, err := stream.Receive()
		if err != nil {
			return c.gitFailed(cmd, err)
		}
		if done := resp.GetDone(); done != nil {
			c.tellPushed(ctx, cmd.Name, done.GetPushed(), errOut)
			if done.GetError() != "" {
				return errors.New(done.GetError())
			}
			return nil
		}
		if _, err := out.Write(resp.GetData()); err != nil {
			return err
		}
	}
}

// gitFailed logs err, a call of the services that failed, and returns what
// the client is told.
func (c *Core) gitFailed(cmd gitssh.Command, err error) error {
	c.cfg.Log.Warn("daemon: git's call of the services failed", "service", cmd.Service, "recipe", cmd.Name, "err", err)
	return errRecipesAway
}

// copyMessages sends what r reads, in messages of at most gitChunk bytes,
// until it ends.
func copyMessages(r io.Reader, send func([]byte) error) error {
	buf := make([]byte, gitChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if err := send(buf[:n]); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// passSSH passes the bytes of conn to node owner, which serves SSH over
// them, and back.
func (c *Core) passSSH(ctx context.Context, owner uuid.UUID, conn net.Conn) error {
	addr, ok := c.addressOf(owner)
	if !ok {
		return fmt.Errorf("daemon: no address is known for %s, which serves the recipes", c.nodeLabel(owner))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.peerClient(addr).GitSSH(transport.WithPeer(ctx, owner))
	if err == nil {
		// The server speaks first too: the call must not wait for conn's
		// first bytes.
		err = stream.SendHeaders()
	}
	if err != nil {
		return fmt.Errorf("daemon: pass a git connection to %s: %w", c.nodeLabel(owner), err)
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		err := copyMessages(conn, func(data []byte) error {
			return stream.Send(&pb.GitSSHRequest{Data: data})
		})
		if err == nil {
			_ = stream.CloseSend()
		}
	}()
	defer func() {
		cancel()
		_ = conn.Close()
		<-sent
		_ = stream.Close()
	}()
	for {
		resp, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("daemon: pass a git connection to %s: %w", c.nodeLabel(owner), err)
		}
		if _, err := conn.Write(resp.GetData()); err != nil {
			return err
		}
	}
}

// peerGit is PeerService's GitSSH, as a node that holds the store serves it.
type peerGit struct{ core *Core }

// GitSSH serves SSH over the bytes of another node's connection, if this
// node's copy of the recipes is in charge.
func (p peerGit) GitSSH(ctx context.Context, stream pbconnect.PeerServiceGitSSHServerStream) error {
	route, err := p.core.routeToCopyInCharge(records.RecipesName)
	if err != nil || !route.here {
		return connect.NewError(connect.CodeUnavailable, "daemon: this node's copy of the recipes isn't in charge")
	}
	release, ok := p.core.gitSlot()
	if !ok {
		return connect.Errorf(connect.CodeResourceExhausted, "daemon: %d git connections are open already", maxGitConnections)
	}
	defer release()
	// SSH takes a net.Conn: a pipe, one end fed from the stream.
	near, far := net.Pipe()
	// A Receive under way heeds no context: the stream's end, as this
	// returns, ends it.
	go func() {
		defer near.Close()
		for {
			req, err := stream.Receive()
			if err != nil {
				return
			}
			if _, err := near.Write(req.GetData()); err != nil {
				return
			}
		}
	}()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer near.Close()
		_ = copyMessages(near, func(data []byte) error { return stream.Send(&pb.GitSSHResponse{Data: data}) })
	}()
	err = p.core.serveSSH(ctx, far)
	<-sent
	if err != nil {
		p.core.cfg.Log.Info("daemon: a git connection another node passed on failed", "err", err)
	}
	return nil
}

// makeSSHHostKey makes the cluster's SSH host key, an Ed25519 key sealed in
// h's store as the cluster's own secrets are, unless it holds one.
func (c *Core) makeSSHHostKey(h *holding) error {
	_, ok, err := records.Secret(h.store, secrets.SecretSSHHostKey)
	if err != nil || ok {
		return err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("daemon: make the SSH host key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("daemon: encode the SSH host key: %w", err)
	}
	dk, err := h.keyring.Current(h.store)
	if err != nil {
		return err
	}
	k, rec, err := secrets.SealRecord(dk, secrets.SecretSSHHostKey, der)
	if err != nil {
		return err
	}
	return c.Write(k, rec)
}
