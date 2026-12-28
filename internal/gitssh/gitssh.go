// Package gitssh is an SSH server of git alone: it runs git-upload-pack and
// git-receive-pack for a client with an authorized key, and nothing else, no
// shell, terminal, forwarding or other command. Its key exchange is
// post-quantum.
package gitssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// Command is what a client asked to run.
type Command struct{ Service, Name, Protocol string }

// Config is what connections are served with.
type Config struct {
	HostKey ssh.Signer
	// Authorized says whether a client with key may run git: key is nil for
	// a client that offers none.
	Authorized func(key ssh.PublicKey) (bool, error)
	// Git runs c over in and out, telling the client of errOut; an error it
	// returns ends the command with status 1.
	Git func(ctx context.Context, c Command, in io.Reader, out, errOut io.Writer) error
}

// handshakeLimit is how long a client has to log in.
const handshakeLimit = 30 * time.Second

var errDenied = errors.New("gitssh: the key is not authorized")

// server is the configuration of the SSH protocol for c.
func (c Config) server() *ssh.ServerConfig {
	check := func(key ssh.PublicKey) (*ssh.Permissions, error) {
		ok, err := c.Authorized(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errDenied
		}
		return nil, nil
	}
	s := &ssh.ServerConfig{
		Config:               ssh.Config{KeyExchanges: []string{ssh.KeyExchangeMLKEM768X25519}},
		NoClientAuth:         true,
		NoClientAuthCallback: func(ssh.ConnMetadata) (*ssh.Permissions, error) { return check(nil) },
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return check(key)
		},
	}
	s.AddHostKey(c.HostKey)
	return s
}

// Serve serves the SSH connection conn until it ends or ctx does, and closes
// it. It returns once every command it ran has returned.
func Serve(ctx context.Context, conn net.Conn, c Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	defer conn.Close()

	late := time.AfterFunc(handshakeLimit, func() { _ = conn.Close() })
	ssc, channels, requests, err := ssh.NewServerConn(conn, c.server())
	late.Stop()
	if err != nil {
		return fmt.Errorf("gitssh: %w", err)
	}
	defer ssc.Close()
	go ssh.DiscardRequests(requests) // refused: among them, forwarding

	var sessions sync.WaitGroup
	defer sessions.Wait()
	for opened := range channels {
		if opened.ChannelType() != "session" {
			_ = opened.Reject(ssh.UnknownChannelType, "git only")
			continue
		}
		channel, requests, err := opened.Accept()
		if err != nil {
			return fmt.Errorf("gitssh: %w", err)
		}
		sessions.Go(func() { c.session(ctx, channel, requests) })
	}
	return nil
}

// session serves one session channel: its environment, then the one command.
func (c Config) session(ctx context.Context, channel ssh.Channel, requests <-chan *ssh.Request) {
	defer channel.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var protocol string
	for req := range requests {
		switch req.Type {
		case "env":
			var env struct{ Name, Value string }
			ok := ssh.Unmarshal(req.Payload, &env) == nil && env.Name == "GIT_PROTOCOL"
			if ok {
				protocol = env.Value
			}
			_ = req.Reply(ok, nil)
		case "exec":
			var exec struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &exec); err != nil {
				_ = req.Reply(false, nil)
				return
			}
			command, ok := parseCommand(exec.Command)
			if !ok {
				_, _ = io.WriteString(channel.Stderr(), "homestead: git only\n")
				_ = req.Reply(false, nil)
				return
			}
			command.Protocol = protocol
			_ = req.Reply(true, nil)
			// The channel's requests end as the client closes it, or the
			// connection does: the command then ends.
			go func() {
				for r := range requests {
					_ = r.Reply(false, nil)
				}
				cancel()
			}()
			status := uint32(0)
			if err := c.Git(ctx, command, channel, channel, channel.Stderr()); err != nil {
				fmt.Fprintf(channel.Stderr(), "homestead: %v\n", err)
				status = 1
			}
			_ = channel.CloseWrite()
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		default: // a shell, a terminal, a subsystem
			_ = req.Reply(false, nil)
			if req.Type == "shell" {
				return
			}
		}
	}
}

// parseCommand reads git's command: a service, and the repository quoted,
// whose leading "/" and trailing ".git" are dropped.
func parseCommand(line string) (Command, bool) {
	service, arg, ok := strings.Cut(line, " ")
	if !ok || service != "git-upload-pack" && service != "git-receive-pack" {
		return Command{}, false
	}
	name, ok := strings.CutPrefix(arg, "'")
	if !ok {
		return Command{}, false
	}
	if name, ok = strings.CutSuffix(name, "'"); !ok {
		return Command{}, false
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "/"), ".git")
	if ociregistry.CheckName(name) != nil {
		return Command{}, false
	}
	return Command{Service: service, Name: name}, true
}
