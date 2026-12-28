// Package gittest runs the machine's git, and its ssh against a gitssh
// server, for tests.
package gittest

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/szatmary/homestead/internal/gitssh"
)

// ServeSSH serves git with config on a port of the loopback address until the
// test ends, and returns its address.
func ServeSSH(t *testing.T, config gitssh.Config) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			serving.Go(func() {
				if err := gitssh.Serve(ctx, conn, config); err != nil {
					t.Log(err)
				}
			})
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		serving.Wait()
	})
	return ln.Addr().String()
}

// Git is the machine's git, with a home and an author of its own.
type Git struct {
	// Env is added to the environment git runs in.
	Env []string

	t    *testing.T
	home string
}

// New skips the test unless the machine has git.
func New(t *testing.T) *Git {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	return &Git{t: t, home: t.TempDir()}
}

// UseSSH has git reach ssh URLs with the machine's ssh, offering the private
// key in the file identity, or none. It skips the test unless that ssh knows
// the server's key exchange.
func (g *Git) UseSSH(identity string) {
	g.t.Helper()
	kex, err := exec.Command("ssh", "-Q", "kex").Output()
	if err != nil || !strings.Contains(string(kex), ssh.KeyExchangeMLKEM768X25519) {
		g.t.Skip("no ssh here that knows " + ssh.KeyExchangeMLKEM768X25519)
	}
	command := "ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -o IdentityAgent=none"
	if identity != "" {
		command += " -i " + identity
	}
	g.Env = append(g.Env, "GIT_SSH_COMMAND="+command)
}

// Run runs git in work with args, and returns its output.
func (g *Git) Run(work string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = work
	cmd.Env = append(append(os.Environ(),
		"HOME="+g.home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com"), g.Env...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Must is Run, which must work.
func (g *Git) Must(work string, args ...string) string {
	g.t.Helper()
	out, err := g.Run(work, args...)
	if err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// Commit writes text to "file" in work, commits it, and returns the commit.
func (g *Git) Commit(work, text string) string {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(work, "file"), []byte(text+"\n"), 0o600); err != nil {
		g.t.Fatal(err)
	}
	g.Must(work, "add", "file")
	g.Must(work, "commit", "-q", "-m", text)
	return g.Must(work, "rev-parse", "HEAD")
}

// WorkTree is a new repository with one commit on main, whose remote origin
// is url.
func (g *Git) WorkTree(url string) string {
	g.t.Helper()
	work := g.t.TempDir()
	g.Must(work, "init", "-q", "-b", "main")
	g.Commit(work, "one")
	g.Must(work, "remote", "add", "origin", url)
	return work
}
