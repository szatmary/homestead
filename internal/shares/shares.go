// Package shares holds the rules of the shares on other machines that
// containers' Remote folders use, and connects to one. A share is an SMB
// share, as a NAS or a Mac offers it, which Homestead logs in to itself, as
// the homestead account: no node needs root, or any setup, per share.
package shares

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cloudsoda/go-smb2"
)

// The longest each field may be. A name is the page's, and a share's the
// longest Windows allows; a user name and a password have room for any a
// NAS gives.
const (
	maxNameBytes     = 64
	maxShareRunes    = 80
	maxUserBytes     = 256
	maxPasswordBytes = 256
	maxMachineBytes  = 253
	maxLabelBytes    = 63
	maxPathBytes     = 1024
)

// CheckName returns an error, in a few words, unless name is a share's
// name: 1 to 64 bytes of UTF-8, with no control character, and no space at
// either end.
func CheckName(name string) error {
	return checkText("the name", name, maxNameBytes, true)
}

// CheckPath returns an error, in a few words, unless p is the folder of a
// share on its node: an absolute, clean path, with / between names, of at
// most 1024 bytes of UTF-8 with no control character, and no space at
// either end.
func CheckPath(p string) error {
	if err := checkText("the folder", p, maxPathBytes, true); err != nil {
		return err
	}
	if !path.IsAbs(p) {
		return errors.New("the folder doesn't start with /")
	}
	if clean := path.Clean(p); clean != p {
		return fmt.Errorf("write the folder as %s", clean)
	}
	return nil
}

// CheckUser returns an error, in a few words, unless user is a user name:
// 1 to 256 bytes of UTF-8, with no control character.
func CheckUser(user string) error {
	return checkText("the user", user, maxUserBytes, false)
}

// CheckPassword returns an error, in a few words, unless password is one:
// 1 to 256 bytes of UTF-8, which the login sends as UTF-16.
func CheckPassword(password string) error {
	switch {
	case password == "":
		return errors.New("the password is empty")
	case len(password) > maxPasswordBytes:
		return fmt.Errorf("the password is over %d bytes", maxPasswordBytes)
	case !utf8.ValidString(password):
		return errors.New("the password is not UTF-8")
	}
	return nil
}

// CheckShare returns an error, in a few words, unless share is the name of
// a share on its machine: 1 to 80 characters, with no control character,
// none of \ / : * ? " < > |, and no space at either end.
func CheckShare(share string) error {
	if err := checkText("the share", share, maxShareRunes*utf8.UTFMax, true); err != nil {
		return err
	}
	if utf8.RuneCountInString(share) > maxShareRunes {
		return fmt.Errorf("the share is over %d characters", maxShareRunes)
	}
	if i := strings.IndexAny(share, `\/:*?"<>|`); i >= 0 {
		return fmt.Errorf("the share has a %c", share[i])
	}
	return nil
}

// CheckMachine returns an error, in a few words, unless machine is an IP
// address, or a host name: dot-separated labels of letters, digits and
// "-", each 1 to 63 bytes, neither starting nor ending with "-", 253 bytes
// in all, with no trailing dot.
func CheckMachine(machine string) error {
	if _, err := netip.ParseAddr(machine); err == nil {
		return nil
	}
	switch {
	case machine == "":
		return errors.New("the machine is empty")
	case len(machine) > maxMachineBytes:
		return fmt.Errorf("the machine is over %d bytes", maxMachineBytes)
	}
	for label := range strings.SplitSeq(machine, ".") {
		switch {
		case label == "":
			return errors.New("the machine has an empty part")
		case len(label) > maxLabelBytes:
			return fmt.Errorf("the machine has a part over %d bytes", maxLabelBytes)
		case label[0] == '-' || label[len(label)-1] == '-':
			return errors.New("the machine has a part starting or ending with -")
		}
		for _, c := range label {
			if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-') {
				return fmt.Errorf("the machine has a %q: write a host name or an IP address", c)
			}
		}
	}
	return nil
}

// checkText returns an error, in a few words, naming what, unless s is 1
// to most bytes of UTF-8 with no control character, and, if trimmed, no
// space at either end.
func checkText(what, s string, most int, trimmed bool) error {
	switch {
	case s == "":
		return fmt.Errorf("%s is empty", what)
	case len(s) > most:
		return fmt.Errorf("%s is over %d bytes", what, most)
	case !utf8.ValidString(s):
		return fmt.Errorf("%s is not UTF-8", what)
	case strings.ContainsFunc(s, unicode.IsControl):
		return fmt.Errorf("%s has a control character", what)
	case trimmed && strings.TrimSpace(s) != s:
		return fmt.Errorf("%s starts or ends with a space", what)
	}
	return nil
}

// Login is what connecting to a share takes.
type Login struct {
	Machine, Share, User, Password string
}

// Dialer dials a machine: discovery.Dialer, which resolves .local names
// itself.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// port is SMB's.
const port = "445"

// Conn is a share connected to, as Connect logs in to it.
type Conn struct {
	login   Login
	conn    net.Conn
	session *smb2.Session
	Share   *smb2.Share
}

// Connect connects to the machine of l with d, logs in, and opens its
// share, within ctx. A failure is a few words for the page, which wrap its
// cause (problemOf).
func Connect(ctx context.Context, d Dialer, l Login) (*Conn, error) {
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(l.Machine, port))
	if err != nil {
		return nil, problemOf(l, stepReach, err)
	}
	// Close the connection if ctx ends while the login waits on it.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	dialer := smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: l.User, Password: l.Password}}
	session, err := dialer.DialConn(ctx, conn, l.Machine)
	if err != nil {
		conn.Close()
		return nil, problemOf(l, stepLogIn, errors.Join(err, ctx.Err()))
	}
	share, err := session.WithContext(ctx).Mount(l.Share)
	if err != nil {
		session.Logoff()
		return nil, problemOf(l, stepOpen, errors.Join(err, ctx.Err()))
	}
	return &Conn{login: l, conn: conn, session: session, Share: share}, nil
}

// Close closes the share, logs off, and closes the connection, within ctx.
// The connection is closed however the rest turns out.
func (c *Conn) Close(ctx context.Context) error {
	return errors.Join(c.Share.WithContext(ctx).Umount(), c.session.WithContext(ctx).Logoff())
}

// Echo asks the machine for an answer, within ctx: whether the connection
// still works.
func (c *Conn) Echo(ctx context.Context) error {
	return c.session.WithContext(ctx).Echo()
}

// Abort closes the connection at once, with no word to the machine: every
// call that waits on it fails.
func (c *Conn) Abort() error {
	return c.conn.Close()
}

// CheckFolder returns nil if sub, a path in the share with / between names,
// is a folder there, within ctx, and otherwise why not, in a few words for
// the page, wrapping its cause.
func (c *Conn) CheckFolder(ctx context.Context, sub string) error {
	info, err := c.Share.WithContext(ctx).Stat(sub)
	words := ""
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil || errors.Is(err, os.ErrNotExist):
		words = "no folder " + sub
	case errors.Is(err, os.ErrPermission):
		words = "no access to " + sub
	case errors.Is(err, context.DeadlineExceeded):
		words = "no answer from " + c.login.Machine
	default:
		words = fmt.Sprintf("can't open %s: %v", sub, err)
	}
	return &problem{words: words, cause: err}
}

// testTimeout bounds Test: a machine that answers takes well under a second.
const testTimeout = 15 * time.Second

// Test connects to the share of l with d, as Connect does, and closes it:
// whether a node can use it. A failure is Connect's.
func Test(ctx context.Context, d Dialer, l Login) error {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	c, err := Connect(ctx, d, l)
	if err != nil {
		return err
	}
	return c.Close(ctx)
}

// loginStep is a step of Connect.
type loginStep int

const (
	stepReach loginStep = iota // dialing the machine
	stepLogIn                  // logging in
	stepOpen                   // opening the share
)

// The NT status codes that problemOf puts in words ([MS-ERREF] 2.3.1).
const (
	statusAccessDenied       = 0xC0000022
	statusLogonFailure       = 0xC000006D
	statusAccountRestriction = 0xC000006E
	statusPasswordExpired    = 0xC0000071
	statusAccountDisabled    = 0xC0000072
	statusBadNetworkName     = 0xC00000CC
	statusAccountLockedOut   = 0xC0000234
)

// problem is why a share can't be used, in a few words for the page,
// wrapping its cause.
type problem struct {
	words string
	cause error
}

func (p *problem) Error() string { return p.words }
func (p *problem) Unwrap() error { return p.cause }

// LogValue is the problem as a log shows it: its words, and its cause.
func (p *problem) LogValue() slog.Value {
	if p.cause == nil {
		return slog.StringValue(p.words)
	}
	return slog.StringValue(p.words + ": " + p.cause.Error())
}

// problemOf returns err, which step of connecting to l failed with, in a
// few words.
func problemOf(l Login, step loginStep, err error) error {
	words := ""
	var status *smb2.ResponseError
	switch {
	case step == stepReach:
		words = "can't reach " + l.Machine
	case errors.Is(err, context.DeadlineExceeded):
		words = "no answer from " + l.Machine
	case errors.As(err, &status) && step == stepLogIn:
		switch status.Code {
		case statusLogonFailure:
			words = "wrong user or password"
		case statusAccountDisabled, statusAccountLockedOut, statusPasswordExpired, statusAccountRestriction:
			words = "the user can't log in"
		}
	case errors.As(err, &status) && step == stepOpen:
		switch status.Code {
		case statusBadNetworkName:
			words = "no share named " + l.Share
		case statusAccessDenied:
			words = "no access to " + l.Share
		}
	}
	if words == "" {
		switch step {
		case stepLogIn:
			words = fmt.Sprintf("can't log in to %s: %v", l.Machine, err)
		default:
			words = fmt.Sprintf("can't open %s: %v", l.Share, err)
		}
	}
	return &problem{words: words, cause: err}
}
