package gitssh_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"golang.org/x/crypto/ssh"

	"github.com/szatmary/homestead/internal/gitssh"
	"github.com/szatmary/homestead/internal/gittest"
	"github.com/szatmary/homestead/internal/repos"
)

func signer(t *testing.T) (ssh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return s, private
}

// serve serves git on a port of the loopback address, letting in the keys
// authorized says, and returns the address.
func serve(t *testing.T, authorized func(ssh.PublicKey) (bool, error)) string {
	t.Helper()
	host, _ := signer(t)
	r := repos.New(osfs.New(t.TempDir()))
	return gittest.ServeSSH(t, gitssh.Config{
		HostKey:    host,
		Authorized: authorized,
		Git: func(ctx context.Context, c gitssh.Command, in io.Reader, out, _ io.Writer) error {
			_, err := r.Serve(ctx, c.Service, c.Name, c.Protocol, in, out)
			return err
		},
	})
}

func anyone(ssh.PublicKey) (bool, error) { return true, nil }

func TestCloneAndPushWithStockSSH(t *testing.T) {
	g := gittest.New(t)
	key, private := signer(t)
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(identity, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	g.UseSSH(identity)
	addr := serve(t, func(offered ssh.PublicKey) (bool, error) {
		return offered != nil && ssh.FingerprintSHA256(offered) == ssh.FingerprintSHA256(key.PublicKey()), nil
	})

	url := "ssh://git@" + addr + "/team/app.git"
	work := g.WorkTree(url)
	g.Must(work, "push", "-q", "origin", "main")
	clone := t.TempDir()
	g.Must(clone, "clone", "-q", url, ".")
	if got, want := g.Must(clone, "rev-parse", "HEAD"), g.Must(work, "rev-parse", "HEAD"); got != want {
		t.Errorf("the clone is at %s, want %s", got, want)
	}
	out, err := g.Run(t.TempDir(), "clone", "ssh://git@"+addr+"/missing", "x")
	if err == nil || !strings.Contains(out, repos.ErrNoRecipe.Error()) {
		t.Errorf("clone of no recipe = %v, %q; want %q", err, out, repos.ErrNoRecipe)
	}
}

func dial(t *testing.T, addr string, config ssh.Config, auth ...ssh.AuthMethod) (*ssh.Client, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sc, channels, requests, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		Config: config, User: "anyone", Auth: auth, HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(sc, channels, requests), nil
}

var postQuantum = ssh.Config{KeyExchanges: []string{ssh.KeyExchangeMLKEM768X25519}}

func TestOnlyGitCommands(t *testing.T) {
	addr := serve(t, anyone)
	connection := func() *ssh.Client {
		client, err := dial(t, addr, postQuantum)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	session := func() *ssh.Session {
		s, err := connection().NewSession()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := session().Shell(); err == nil {
		t.Error("a shell was started")
	}
	if err := session().RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Error("a terminal was given")
	}
	if err := session().RequestSubsystem("sftp"); err == nil {
		t.Error("a subsystem was started")
	}
	for _, command := range []string{
		"ls",
		"git-upload-archive 'app'",
		"git-upload-pack app",
		"git-upload-pack '../app'",
		"git-upload-pack '/a/../../app'",
		"git-receive-pack 'app'; ls",
		"git-receive-pack 'app' 'other'",
		"git-shell -c 'ls'",
	} {
		if err := session().Start(command); err == nil {
			t.Errorf("%q was run", command)
		}
	}
	client := connection()
	if _, err := client.Dial("tcp", "127.0.0.1:22"); err == nil {
		t.Error("a port was forwarded")
	}
	if _, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Error("a port was forwarded back")
	}
}

func TestUnknownKeyRefused(t *testing.T) {
	addr := serve(t, func(ssh.PublicKey) (bool, error) { return false, nil })
	key, _ := signer(t)
	for what, auth := range map[string][]ssh.AuthMethod{"no key": nil, "an unknown key": {ssh.PublicKeys(key)}} {
		if _, err := dial(t, addr, postQuantum, auth...); err == nil {
			t.Errorf("a client with %s got in", what)
		}
	}
	failing := serve(t, func(ssh.PublicKey) (bool, error) { return true, errors.New("the keys can't be read") })
	if _, err := dial(t, failing, postQuantum, ssh.PublicKeys(key)); err == nil {
		t.Error("a client got in while the keys can't be read")
	}
}

func TestClassicalKeyExchangeRefused(t *testing.T) {
	addr := serve(t, anyone)
	_, err := dial(t, addr, ssh.Config{KeyExchanges: []string{ssh.KeyExchangeCurve25519}})
	var negotiation *ssh.AlgorithmNegotiationError
	if !errors.As(err, &negotiation) {
		t.Errorf("a classical key exchange = %v, want no algorithm in common", err)
	}
}

// One connection runs one command.
func TestOneSessionAConnection(t *testing.T) {
	client, err := dial(t, serve(t, anyone), postQuantum)
	if err != nil {
		t.Fatal(err)
	}
	first, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.NewSession(); err == nil {
		t.Error("a second session was given")
	}
	_ = first.Close()
	if _, err := client.NewSession(); err == nil {
		t.Error("a session was given after the first")
	}
}

// A client that says nothing more is let go.
func TestAnIdleConnectionIsClosed(t *testing.T) {
	host, _ := signer(t)
	ran := make(chan error, 1)
	addr := gittest.ServeSSH(t, gitssh.Config{
		HostKey:    host,
		Authorized: anyone,
		Git: func(_ context.Context, _ gitssh.Command, in io.Reader, out, _ io.Writer) error {
			_, err := io.Copy(out, in)
			ran <- err
			return err
		},
		Idle: 200 * time.Millisecond,
	})
	client, err := dial(t, addr, postQuantum)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := session.Start("git-receive-pack 'app'"); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(ended)
	}()
	for what, done := range map[string]func(){"the connection": func() { <-ended }, "its command": func() { <-ran }} {
		waited := make(chan struct{})
		go func() { done(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s goes on", what)
		}
	}
}
