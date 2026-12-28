package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
	"golang.org/x/crypto/ssh"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// A repository elsewhere is fetched into the repository of the recipe's
// name, so that it is read as a hosted one is.

// defaultUser is the user a source is logged in to as, if its URL names
// none.
const defaultUser = "git"

// ParseSource returns the address s of a repository elsewhere:
// ssh://[user@]host[:port]/path, user@host:path, or https://host/path with
// no user in it. No password is in it either way.
func ParseSource(s string) (*url.URL, error) {
	bad := errors.New("the url is ssh://, user@host:path or https:// with no user in it")
	var u *url.URL
	var err error
	if strings.Contains(s, "://") {
		u, err = url.Parse(s)
	} else if user, _, ok := strings.Cut(s, "@"); ok && user != "" && !strings.ContainsAny(user, "/: ") {
		u, err = transport.ParseURL(s)
	} else {
		return nil, bad
	}
	if err != nil || u.Hostname() == "" || strings.Trim(u.Path, "/") == "" {
		return nil, bad
	}
	_, password := u.User.Password()
	switch {
	case u.Scheme == "https" && u.User == nil:
	case u.Scheme == "ssh" && !password:
	default:
		return nil, bad
	}
	return u, nil
}

// Remote is a repository elsewhere, and what reaches it.
type Remote struct {
	URL string // as ParseSource takes it
	// Secret is an SSH source's private key, unencrypted, or an HTTPS one's
	// token; empty for an HTTPS source that needs none.
	Secret []byte
	// HostKey is the host key an SSH source must show; nil takes whichever
	// it shows.
	HostKey ssh.PublicKey
	// HTTP makes the calls of an HTTPS source; nil for the default.
	HTTP *http.Client
}

// Fetch fetches main and the tags of from into the repository name, which it
// holds only as each ref changes, and returns the host key an SSH source
// showed: nil for HTTPS.
func (r *Repos) Fetch(ctx context.Context, name string, from Remote) (hostKey ssh.PublicKey, err error) {
	if err := ociregistry.CheckName(name); err != nil {
		return nil, err
	}
	u, err := ParseSource(from.URL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var options []client.Option
	login := &sshLogin{from: from, user: defaultUser}
	switch u.Scheme {
	case "ssh":
		if login.signer, err = ssh.ParsePrivateKey(from.Secret); err != nil {
			return nil, fmt.Errorf("the secret is no unencrypted private key: %w", err)
		}
		if name := u.User.Username(); name != "" {
			login.user = name
		}
		options = append(options, client.WithSSHAuth(login), client.WithDialer(func(dial context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(dial, network, addr)
			if err == nil {
				// An SSH connection heeds no context of its own.
				context.AfterFunc(ctx, func() { _ = conn.Close() })
			}
			return conn, err
		}))
	default:
		if token := strings.TrimSpace(string(from.Secret)); token != "" {
			options = append(options, client.WithHTTPAuth(&githttp.BasicAuth{Username: defaultUser, Password: token}))
		}
		if from.HTTP != nil {
			options = append(options, client.WithHTTPClient(from.HTTP))
		}
	}

	done, err := r.write(name, false)
	if err != nil {
		return nil, err
	}
	defer done()
	l := r.repository(name)
	st, err := r.writableStorage(name, func() func() {
		l.Lock()
		return l.Unlock
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	err = git.NewRemote(st, &config.RemoteConfig{Name: git.DefaultRemoteName, URLs: []string{from.URL}}).FetchContext(ctx, &git.FetchOptions{
		RefSpecs:      []config.RefSpec{"+refs/heads/main:refs/heads/main", "+refs/tags/*:refs/tags/*"},
		Tags:          plumbing.NoTags, // the second refspec is them
		Force:         true,
		ClientOptions: options,
	})
	if login.changed != nil {
		return nil, login.changed // the handshake's error may not carry it
	}
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil, err
	}
	return login.seen, nil
}

// sshLogin logs in to an SSH source with its key, and checks its host key.
type sshLogin struct {
	from    Remote
	user    string
	signer  ssh.Signer
	seen    ssh.PublicKey // the source's host key
	changed error         // why it was refused
}

func (l *sshLogin) ClientConfig(context.Context, *transport.Request) (*ssh.ClientConfig, error) {
	// Named, or go-git looks for a known_hosts file.
	algorithms := ssh.SupportedAlgorithms().HostKeys
	if key := l.from.HostKey; key != nil {
		algorithms = []string{key.Type()}
		if key.Type() == ssh.KeyAlgoRSA {
			algorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
		}
	}
	return &ssh.ClientConfig{
		User:              l.user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(l.signer)},
		HostKeyAlgorithms: algorithms,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if kept := l.from.HostKey; kept != nil && !bytes.Equal(kept.Marshal(), key.Marshal()) {
				l.changed = fmt.Errorf("the server's host key changed: it was %s, and is %s", ssh.FingerprintSHA256(kept), ssh.FingerprintSHA256(key))
				return l.changed
			}
			l.seen = key
			return nil
		},
	}, nil
}
