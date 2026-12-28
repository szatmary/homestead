package clustertest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"
	"golang.org/x/crypto/ssh"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// git over SSH (daemon/gitssh.go), as a client reaches it at any node's git
// port.

// gitPort is the git port of a cluster that sets none.
const gitPort = "7422"

// recipesCluster is a cluster of two leader-eligible nodes and a worker,
// whose recipes are served, through the worker too.
func recipesCluster(t *testing.T) (c *Cluster, a, b, w *Node) {
	t.Helper()
	c, a, b, w = kvCluster(t)
	for _, n := range []*Node{a, b, w} {
		c.Eventually(func() bool {
			_, err := c.fetch(t, n, gitPort, "none")
			return err != nil && strings.Contains(err.Error(), "no such recipe")
		}, n.Name+" doesn't serve the recipes")
	}
	return c, a, b, w
}

// sshAt logs in at n's port, with signer's key, or none, and returns the
// client and the key n showed.
func (c *Cluster) sshAt(t *testing.T, n *Node, port string, signer ssh.Signer) (*ssh.Client, ssh.PublicKey, error) {
	t.Helper()
	host, _, err := net.SplitHostPort(n.addr)
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(host, port)
	conn, err := c.net.dialer(browserAddr).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	var hostKey ssh.PublicKey
	config := &ssh.ClientConfig{
		Config: ssh.Config{KeyExchanges: []string{ssh.KeyExchangeMLKEM768X25519}},
		User:   "git",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			hostKey = key
			return nil
		},
	}
	if signer != nil {
		config.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}
	sc, channels, requests, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	client := ssh.NewClient(sc, channels, requests)
	t.Cleanup(func() { _ = client.Close() })
	return client, hostKey, nil
}

// gitRun is one git command under way over SSH.
type gitRun struct {
	client  *ssh.Client
	session *ssh.Session
	in      io.WriteCloser
	out     io.Reader
	errOut  bytes.Buffer
}

func (c *Cluster) git(t *testing.T, n *Node, port, command string) (*gitRun, error) {
	t.Helper()
	client, _, err := c.sshAt(t, n, port, nil)
	if err != nil {
		return nil, err
	}
	r := &gitRun{client: client}
	if r.session, err = client.NewSession(); err != nil {
		return nil, err
	}
	r.session.Stderr = &r.errOut
	if r.in, err = r.session.StdinPipe(); err != nil {
		return nil, err
	}
	if r.out, err = r.session.StdoutPipe(); err != nil {
		return nil, err
	}
	return r, r.session.Start(command)
}

// advertised reads the refs the server advertises.
func (r *gitRun) advertised() (string, error) {
	var refs strings.Builder
	for {
		length, line, err := pktline.ReadLine(r.out)
		if err != nil {
			return refs.String(), err
		}
		if length == pktline.Flush {
			return refs.String(), nil
		}
		refs.Write(line)
	}
}

// done ends the command, and returns what it failed with, as told.
func (r *gitRun) done() error {
	_ = r.in.Close()
	_, _ = io.Copy(io.Discard, r.out)
	defer r.client.Close()
	if err := r.session.Wait(); err != nil {
		return errors.New(err.Error() + ": " + r.errOut.String())
	}
	return nil
}

// fetch lists the refs of the recipe name, through n.
func (c *Cluster) fetch(t *testing.T, n *Node, port, name string) (string, error) {
	t.Helper()
	r, err := c.git(t, n, port, "git-upload-pack '"+name+"'")
	if err != nil {
		return "", err
	}
	refs, err := r.advertised()
	if err == nil {
		err = pktline.WriteFlush(r.in)
	}
	if failed := r.done(); failed != nil {
		return refs, failed
	}
	return refs, err
}

// push pushes a commit of an empty tree to main of the recipe name, through
// n, and returns the commit.
func (c *Cluster) push(t *testing.T, n *Node, name string) string {
	t.Helper()
	commit, _ := c.pushFiles(t, n, name, plumbing.ZeroHash, nil)
	return commit
}

// pushFiles pushes a commit of the files, by name, to main of the recipe
// name, which is at old, through n, and returns the commit, and what the
// pusher was told.
func (c *Cluster) pushFiles(t *testing.T, n *Node, name string, old plumbing.Hash, files map[string]string) (string, string) {
	t.Helper()
	objects := memory.NewStorage()
	store := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		encoded := objects.NewEncodedObject()
		if err := o.Encode(encoded); err != nil {
			t.Fatal(err)
		}
		hash, err := objects.SetEncodedObject(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	root := &object.Tree{}
	sent := []plumbing.Hash{}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		blob := objects.NewEncodedObject()
		blob.SetType(plumbing.BlobObject)
		w, err := blob.Writer()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, files[file]); err != nil {
			t.Fatal(err)
		}
		hash, err := objects.SetEncodedObject(blob)
		if err != nil {
			t.Fatal(err)
		}
		root.Entries = append(root.Entries, object.TreeEntry{Name: file, Mode: filemode.Regular, Hash: hash})
		sent = append(sent, hash)
	}
	tree := store(root)
	who := object.Signature{Name: "Test", Email: "test@example.com", When: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	commit := store(&object.Commit{Author: who, Committer: who, Message: "one\n", TreeHash: tree})

	r, err := c.git(t, n, gitPort, "git-receive-pack '"+name+"'")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.advertised(); err != nil {
		t.Fatalf("push: %v: %s", err, r.errOut.String())
	}
	command := old.String() + " " + commit.String() + " refs/heads/main\x00report-status\n"
	if _, err := pktline.Writef(r.in, "%s", command); err != nil {
		t.Fatal(err)
	}
	if err := pktline.WriteFlush(r.in); err != nil {
		t.Fatal(err)
	}
	if _, err := packfile.NewEncoder(r.in, objects, false).Encode(append(sent, commit, tree), 0); err != nil {
		t.Fatal(err)
	}
	_ = r.in.Close()
	report, err := r.advertised()
	if err != nil || !strings.Contains(report, "ok refs/heads/main") {
		t.Fatalf("push: report %q, %v: %s", report, err, r.errOut.String())
	}
	if err := r.done(); err != nil {
		t.Fatalf("push: %v", err)
	}
	return commit.String(), r.errOut.String()
}

// A push through a worker reaches the copy in charge, and a fetch through
// every node sees it, behind one host key, which housekeeping doesn't
// remake.
func TestGitThroughAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := recipesCluster(t)
		_, before, err := c.sshAt(t, a, gitPort, nil)
		if err != nil {
			t.Fatal(err)
		}
		commit := c.push(t, w, "team/app")
		c.Advance(3 * oneRound)
		for _, n := range []*Node{a, b, w} {
			refs, err := c.fetch(t, n, gitPort, "team/app")
			if err != nil || !strings.Contains(refs, commit+" refs/heads/main") {
				t.Errorf("fetch through %s = %q, %v; want main at %s", n.Name, refs, err, commit)
			}
			_, key, err := c.sshAt(t, n, gitPort, nil)
			if err != nil || !bytes.Equal(key.Marshal(), before.Marshal()) {
				t.Errorf("%s shows another host key than %s did (%v)", n.Name, a.Name, err)
			}
		}
	})
}

// sshKey is a new client key, and its .pub line.
func sshKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return signer, string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
}

// While the cluster is open anyone gets in, and no key is added. Once a
// password is set, only an added key does, until it is removed.
func TestSSHLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := recipesCluster(t)
		added, line := sshKey(t)
		unknown, _ := sshKey(t)
		api := c.publicAPI(t, browserAddr, a)

		_, err := api.sshKeys.Add(t.Context(), &pb.SSHKeyServiceAddRequest{Name: "laptop", PublicKey: line})
		wantCode(t, "SSHKeyService.Add while open", err, connect.CodeFailedPrecondition)
		login := func(n *Node, signer ssh.Signer) error {
			_, _, err := c.sshAt(t, n, gitPort, signer)
			return err
		}
		if err := login(w, nil); err != nil {
			t.Errorf("no key while open: %v", err)
		}

		passwordSet(t, a)
		session := withCookie(t.Context(), logInThrough(t, api))
		for what, bad := range map[string]string{
			"not a key": "hello", "two keys": line + line, "a key with options": "no-pty " + line,
		} {
			_, err := api.sshKeys.Add(ownCall(session), &pb.SSHKeyServiceAddRequest{Name: "x", PublicKey: bad})
			wantCode(t, "SSHKeyService.Add of "+what, err, connect.CodeInvalidArgument)
		}
		resp, err := api.sshKeys.Add(ownCall(session), &pb.SSHKeyServiceAddRequest{PublicKey: strings.TrimSpace(line) + " laptop"})
		if err != nil || resp.GetKey().GetName() != "laptop" || resp.GetKey().GetFingerprint() != ssh.FingerprintSHA256(added.PublicKey()) {
			t.Fatalf("SSHKeyService.Add = %v, %v; want the key, named by its comment", resp, err)
		}
		_, err = api.sshKeys.Add(ownCall(session), &pb.SSHKeyServiceAddRequest{Name: "again", PublicKey: line})
		wantCode(t, "SSHKeyService.Add of a key added", err, connect.CodeAlreadyExists)
		c.Advance(oneRound)

		for _, n := range []*Node{a, w} {
			c.Eventually(func() bool { return login(n, nil) != nil }, n.Name+" still lets in a client with no key")
			if login(n, unknown) == nil {
				t.Errorf("%s let in an unknown key", n.Name)
			}
			if err := login(n, added); err != nil {
				t.Errorf("%s refused the key added: %v", n.Name, err)
			}
		}
		if _, err := api.sshKeys.Remove(ownCall(session), &pb.SSHKeyServiceRemoveRequest{Id: resp.GetKey().GetId()}); err != nil {
			t.Fatal(err)
		}
		c.Eventually(func() bool { return login(a, added) != nil }, "a removed key still gets in")
	})
}

// The git port is a setting of the cluster: every node, workers too, moves
// to it.
func TestGitPortMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := recipesCluster(t)
		api := c.publicAPI(t, browserAddr, w)
		got, err := api.settings.Get(t.Context(), &pb.SettingsServiceGetRequest{})
		if err != nil || got.GetSettings().GetGitPort() != 7422 {
			t.Fatalf("SettingsService.Get = %v, %v; want the default git port", got, err)
		}
		for _, port := range []uint32{80, 7443, 7444, 7445, 70000} {
			_, err := api.settings.Set(t.Context(), &pb.SettingsServiceSetRequest{Settings: &pb.ClusterSettings{GitPort: &port}})
			wantCode(t, "SettingsService.Set of a port no node can take", err, connect.CodeInvalidArgument)
		}
		port := uint32(2222)
		if _, err := api.settings.Set(t.Context(), &pb.SettingsServiceSetRequest{Settings: &pb.ClusterSettings{GitPort: &port}}); err != nil {
			t.Fatal(err)
		}
		c.Advance(oneRound)
		for _, n := range []*Node{a, b, w} {
			c.Eventually(func() bool {
				_, _, moved := c.sshAt(t, n, "2222", nil)
				_, _, left := c.sshAt(t, n, gitPort, nil)
				return moved == nil && left != nil
			}, n.Name+" didn't move to the new git port")
		}
	})
}

// portRetry is how long a node waits before it tries a port again.
const portRetry = 10 * time.Second

// The registry's and the services' ports are settings too: every node
// serves pulls on the new one and has its Podman pull from it, with nothing
// restarted, and the nodes that hold the store publish their services on
// theirs. A port another program holds leaves the earlier one serving.
func TestLoopbackPortsMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := recipesCluster(t)
		api := c.publicAPI(t, browserAddr, w)
		set := func(settings *pb.ClusterSettings) error {
			_, err := api.settings.Set(t.Context(), &pb.SettingsServiceSetRequest{Settings: settings})
			return err
		}
		port := func(p uint32) *uint32 { return &p }
		for _, clash := range []*pb.ClusterSettings{
			{RegistryPort: port(7444)},
			{ServicesPort: port(7422)},
			{RegistryPort: port(9000), ServicesPort: port(9000)},
			{ServicesPort: port(7443)},
			{},
		} {
			wantCode(t, "SettingsService.Set of ports that can't be", set(clash), connect.CodeInvalidArgument)
		}
		pulls := func(n *Node, p string) error {
			host, _, err := net.SplitHostPort(n.pullsAddr)
			if err != nil {
				t.Fatal(err)
			}
			transport := &http.Transport{DialContext: c.net.dialer(net.JoinHostPort(host, p)).DialContext, DisableKeepAlives: true}
			resp, err := (&http.Client{Transport: transport}).Get("http://" + net.JoinHostPort(host, p) + "/v2/")
			if err != nil {
				return err
			}
			return resp.Body.Close()
		}
		loopback, _, err := net.SplitHostPort(w.pullsAddr)
		if err != nil {
			t.Fatal(err)
		}
		held, err := c.net.listen(net.JoinHostPort(loopback, "9445"))
		if err != nil {
			t.Fatal(err)
		}
		if err := set(&pb.ClusterSettings{RegistryPort: port(9445), ServicesPort: port(9444)}); err != nil {
			t.Fatal(err)
		}
		c.Advance(oneRound)
		c.Eventually(func() bool { return pulls(a, "9445") == nil && pulls(b, "9445") == nil }, "the pulls didn't move")
		if err := pulls(w, "7445"); err != nil {
			t.Errorf("the pulls left their port while the new one is held: %v", err)
		}
		if got := w.engine.PullsFrom(); got != net.JoinHostPort("127.0.0.1", "7445") {
			t.Errorf("Podman pulls from %q while the new port is held", got)
		}
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
		c.Advance(portRetry)
		c.Eventually(func() bool { return pulls(w, "9445") == nil && pulls(w, "7445") != nil }, "the held port wasn't tried again")
		for _, n := range []*Node{a, b, w} {
			if got := n.engine.PullsFrom(); got != net.JoinHostPort("127.0.0.1", "9445") {
				t.Errorf("%s's Podman pulls from %q", n.Name, got)
			}
		}
		for _, n := range []*Node{a, b} {
			if got := n.services.Port(); got != 9444 {
				t.Errorf("%s's services are published on %d", n.Name, got)
			}
		}
	})
}

// A node has so many git connections, and no more, until one ends.
func TestGitConnectionsAreCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := recipesCluster(t)
		for _, n := range []*Node{a, w} {
			var open []*ssh.Client
			c.Eventually(func() bool {
				client, _, err := c.sshAt(t, n, gitPort, nil)
				if err == nil {
					open = append(open, client)
				}
				return err != nil || len(open) > 16
			}, n.Name+" takes connections without end")
			if len(open) != 16 {
				t.Errorf("%s took %d connections, want 16", n.Name, len(open))
			}
			_ = open[0].Close()
			c.Eventually(func() bool {
				client, _, err := c.sshAt(t, n, gitPort, nil)
				if err == nil {
					open[0] = client
				}
				return err == nil
			}, n.Name+" takes no connection once one ended")
			for _, client := range open {
				_ = client.Close()
			}
			synctest.Wait()
		}
	})
}
