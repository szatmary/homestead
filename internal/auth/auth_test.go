package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// start is the fake wall time at which every test begins.
var start = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// cluster stands in for the CA certificate fingerprint wraps are bound to.
const cluster = "home"

// The network addresses tests call from.
const (
	addrA = "192.0.2.1"
	addrB = "192.0.2.2"
	addrC = "192.0.2.3"
)

// fixture is a Service on a node that leads. The node's store holds the
// cluster's data key, wrapped for the node, and its keyring holds the key.
type fixture struct {
	store storetest.Fixture
	clock *clock.Fake
	node  *leader
	svc   *Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	wall := clock.NewFake(start)
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	f := storetest.NewFor(t, id.ID, wall)
	dk := secrets.NewDataKey()
	wrapKey, wrap, err := secrets.WrapRecord(dk, cluster, id.ID, id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	f.PutRaw(t, wrapKey, wrap)
	f.Put(t, store.Key{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}, &pb.SettingRecord{Name: records.SettingCurrentDataKey, Value: dk.ID})
	keyring := secrets.NewKeyring(id, cluster)
	if unusable, err := keyring.Refresh(f.Store); err != nil || len(unusable) != 0 {
		t.Fatalf("Refresh = %v, %v", unusable, err)
	}
	n := &leader{f: f, keyring: keyring}
	return &fixture{store: f, clock: wall, node: n, svc: NewService(n, wall)}
}

// leader is a node that leads, as a Service's Node, as daemon.Core is: it
// lends its store and keyring (WithStore), and it stores a record, or a
// deletion marker, only if records.Check accepts it.
//   - A test sets fail to make chosen writes fail, as they do on a node that
//     stops leading or whose disk fails: a write or delete of a key for which
//     fail returns an error fails with it, and changes nothing.
//   - A test sets released to make the node hold no store, as a node demoted
//     to worker does: WithStore, Write and Delete then fail with errNoStore.
type leader struct {
	f        storetest.Fixture
	keyring  *secrets.Keyring
	fail     func(k store.Key, deleting bool) error
	released bool
}

// errWriteFailed is the error of a write that a test makes fail.
var errWriteFailed = errors.New("the test failed this write")

// errNoStore is the error of the fixture's node once it holds no store.
var errNoStore = errors.New("the test's node holds no store")

func (l *leader) WithStore(use func(*store.Store, *secrets.Keyring) error) error {
	if l.released {
		return errNoStore
	}
	return use(l.f.Store, l.keyring)
}

func (l *leader) Write(k store.Key, value []byte) error {
	if l.released {
		return errNoStore
	}
	if l.fail != nil {
		if err := l.fail(k, false); err != nil {
			return err
		}
	}
	if err := records.Check(store.Record{Key: k, Value: value}); err != nil {
		return err
	}
	_, err := l.f.Store.Put(l.f.Clock, k, value, false)
	return err
}

func (l *leader) Delete(k store.Key) error {
	if l.released {
		return errNoStore
	}
	if l.fail != nil {
		if err := l.fail(k, true); err != nil {
			return err
		}
	}
	if err := records.Check(store.Record{Key: k, Deleted: true}); err != nil {
		return err
	}
	_, err := l.f.Store.Delete(l.f.Clock, k)
	return err
}

// failSessionDeletes fails every delete of a session record.
func failSessionDeletes(k store.Key, deleting bool) error {
	if deleting && k.Kind == store.KindSession {
		return errWriteFailed
	}
	return nil
}

// failAdminPasswordWrites fails every write of the admin password's secret.
func failAdminPasswordWrites(k store.Key, deleting bool) error {
	if !deleting && k == (store.Key{Kind: store.KindSecret, ID: secrets.SecretAdminPassword}) {
		return errWriteFailed
	}
	return nil
}

// cheapHash returns a hash of password made with Argon2id parameters far
// below hashPassword's, which verifyPassword reads from the encoding. Tests
// that need a stored password, but not the cost of a real hash, store one.
func cheapHash(password string) string {
	salt := make([]byte, hashSaltBytes)
	rand.Read(salt)
	params := argonParams{memoryKiB: 8, passes: 1, lanes: 1}
	return passwordHash{params: params, salt: salt, key: params.key(password, salt, hashKeyBytes)}.encode()
}

// setPassword stores a cheap hash of password as the admin password, as a
// completed setup leaves one.
func (f *fixture) setPassword(t *testing.T, password string) {
	t.Helper()
	if err := f.svc.putSecret(secrets.SecretAdminPassword, []byte(cheapHash(password))); err != nil {
		t.Fatal(err)
	}
}

// login sets the admin password and logs in with it from addrA, and returns
// the session cookie.
func (f *fixture) login(t *testing.T) *http.Cookie {
	t.Helper()
	f.setPassword(t, "correct horse")
	c, err := f.svc.Login("correct horse", addrA)
	if err != nil {
		t.Fatalf("Login = %v", err)
	}
	return c
}

func (f *fixture) issueCode(t *testing.T) string {
	t.Helper()
	code, err := f.svc.IssueSetupCode(t.Context())
	if err != nil {
		t.Fatalf("IssueSetupCode = %v", err)
	}
	return code
}

// holdGate holds f's hashGate, as a hash under way does, until the function
// it returns is called, or else until the test ends.
func (f *fixture) holdGate(t *testing.T) (release func()) {
	t.Helper()
	hashing, done := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- f.svc.gate.run(func() error {
			close(hashing)
			<-done
			return nil
		})
	}()
	<-hashing
	release = sync.OnceFunc(func() {
		close(done)
		if err := <-held; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(release)
	return release
}

// gateHeld reports whether a hash holds svc's hashGate.
func gateHeld(svc *Service) bool { return len(svc.gate.slot) == 1 }

func (f *fixture) createToken(t *testing.T, name string, scope Scope) (string, *pb.TokenRecord) {
	t.Helper()
	plain, rec, err := f.svc.CreateToken(name, scope)
	if err != nil {
		t.Fatalf("CreateToken = %v", err)
	}
	return plain, rec
}

func wantSetupNeeded(t *testing.T, svc *Service, want bool) {
	t.Helper()
	if got, err := svc.SetupNeeded(); err != nil || got != want {
		t.Fatalf("SetupNeeded = %v, %v; want %v", got, err, want)
	}
}

// wantErr fails unless err is target.
func wantErr(t *testing.T, what string, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s = %v, want %v", what, err, target)
	}
}

// cookieHeader returns the request headers of a browser that holds c.
func cookieHeader(c *http.Cookie) http.Header {
	r := &http.Request{Header: http.Header{}}
	r.AddCookie(c)
	return r.Header
}

// bearerHeader returns the request headers of a client that holds token.
func bearerHeader(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

// Setup is needed exactly while a setup code is outstanding (controller's
// ruling): from IssueSetupCode, which homestead reset-password calls, to
// CompleteSetup.
func TestSetupFlow(t *testing.T) {
	f := newFixture(t)
	wantSetupNeeded(t, f.svc, false) // no code has been issued
	code := f.issueCode(t)
	wantSetupNeeded(t, f.svc, true)

	if err := f.svc.CompleteSetup(code, "correct horse", addrA); err != nil {
		t.Fatalf("CompleteSetup = %v", err)
	}
	wantSetupNeeded(t, f.svc, false)
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login with the password set up = %v", err)
	}

	wantErr(t, "CompleteSetup with the code again", f.svc.CompleteSetup(code, "battery staple", addrA), ErrSetupDone)
	if _, ok, err := records.Secret(f.store.Store, secrets.SecretSetupCode); ok || err != nil {
		t.Fatalf("the setup code's secret after setup: present %v, %v; want it deleted", ok, err)
	}
}

func TestSetupWrongCode(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	wrong := "ABCDEFGH"
	if code == wrong {
		wrong = "HGFEDCBA"
	}

	wantErr(t, "CompleteSetup with a wrong code", f.svc.CompleteSetup(wrong, "correct horse", addrA), ErrBadCode)
	wantSetupNeeded(t, f.svc, true)

	// A wrong code counts as a failure for its address, which waits a second
	// before its next attempt. Another address does not wait.
	wantErr(t, "CompleteSetup from the same address at once", f.svc.CompleteSetup(code, "correct horse", addrA), ErrRateLimited)
	if err := f.svc.CompleteSetup(code, "correct horse", addrB); err != nil {
		t.Fatalf("CompleteSetup from another address = %v", err)
	}
	wantSetupNeeded(t, f.svc, false)
}

// CompleteSetup takes the code in either case: the alphabet has no letters
// that case could confuse (controller's ruling).
func TestCompleteSetupAcceptsTheCodeInLowerCase(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	if err := f.svc.CompleteSetup(strings.ToLower(code), "correct horse", addrA); err != nil {
		t.Fatalf("CompleteSetup with %q, the code in lower case = %v", strings.ToLower(code), err)
	}
	wantSetupNeeded(t, f.svc, false)
}

// The bounds of a new password: at least 8 characters, counted as Unicode
// code points, and at most 1024 bytes (controller's ruling). "é" is one code
// point of two bytes, so each bound is tested where the other unit differs.
var (
	shortestPassword = strings.Repeat("é", 8)         // 8 code points, 16 bytes
	tooShortPassword = strings.Repeat("é", 7)         // 7 code points, 14 bytes
	longestPassword  = strings.Repeat("é", 512)       // 1024 bytes, 512 code points
	tooLongPassword  = strings.Repeat("é", 512) + "a" // 1025 bytes, 513 code points
)

// CompleteSetup refuses a new password outside the bounds before it checks
// the code: the refusal leaves the code outstanding, and is not a failed
// attempt, so the address need not wait.
func TestCompleteSetupPasswordLength(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	for name, password := range map[string]string{"7 code points": tooShortPassword, "1025 bytes": tooLongPassword, "no password": ""} {
		wantErr(t, "CompleteSetup with "+name, f.svc.CompleteSetup(code, password, addrA), ErrPasswordLength)
	}
	wantSetupNeeded(t, f.svc, true)
	if err := f.svc.CompleteSetup(code, shortestPassword, addrA); err != nil {
		t.Fatalf("CompleteSetup with 8 code points = %v", err)
	}

	code = f.issueCode(t)
	if err := f.svc.CompleteSetup(code, longestPassword, addrA); err != nil {
		t.Fatalf("CompleteSetup with 1024 bytes = %v", err)
	}
	if _, err := f.svc.Login(longestPassword, addrA); err != nil {
		t.Fatalf("Login with the 1024-byte password = %v", err)
	}
}

func TestIssueSetupCodeReplacesTheCode(t *testing.T) {
	f := newFixture(t)
	first := f.issueCode(t)
	second := f.issueCode(t)
	if first == second {
		t.Fatalf("two setup codes are both %q", first)
	}
	wantErr(t, "CompleteSetup with the replaced code", f.svc.CompleteSetup(first, "correct horse", addrA), ErrBadCode)
	if err := f.svc.CompleteSetup(second, "correct horse", addrB); err != nil {
		t.Fatalf("CompleteSetup with the new code = %v", err)
	}
}

// homestead reset-password issues a new code (spec §15), with which a new
// admin password replaces the one the owner forgot. Setup is needed again,
// so the web page shows its setup form (controller's ruling), and the old
// password logs in until the setup completes.
func TestResetPasswordIssuesNewCode(t *testing.T) {
	f := newFixture(t)
	first := f.issueCode(t)
	if err := f.svc.CompleteSetup(first, "forgotten", addrA); err != nil {
		t.Fatalf("CompleteSetup = %v", err)
	}
	wantSetupNeeded(t, f.svc, false)
	f.clock.Advance(time.Second) // out of the overall limit's window

	second := f.issueCode(t)
	if second == first {
		t.Fatalf("the reset code is the setup code %q", first)
	}
	wantSetupNeeded(t, f.svc, true)
	if _, err := f.svc.Login("forgotten", addrB); err != nil {
		t.Fatalf("Login with the old password before the reset completes = %v", err)
	}
	wantErr(t, "CompleteSetup with the spent code", f.svc.CompleteSetup(first, "remembered", addrA), ErrBadCode)
	if err := f.svc.CompleteSetup(second, "remembered", addrB); err != nil {
		t.Fatalf("CompleteSetup with the reset code = %v", err)
	}
	wantSetupNeeded(t, f.svc, false)

	if _, err := f.svc.Login("remembered", addrB); err != nil {
		t.Fatalf("Login with the new password = %v", err)
	}
	_, err := f.svc.Login("forgotten", addrC)
	wantErr(t, "Login with the old password", err, ErrBadPassword)
	wantErr(t, "CompleteSetup with the reset code again", f.svc.CompleteSetup(second, "a third password", addrC), ErrSetupDone)
}

func TestNewSetupCode(t *testing.T) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	format := regexp.MustCompile(`^[` + alphabet + `]{8}$`)
	seen := map[rune]bool{}
	codes := map[string]bool{}
	for range 400 {
		code := newSetupCode()
		if !format.MatchString(code) {
			t.Fatalf("code %q is not 8 characters of %s", code, alphabet)
		}
		for _, r := range code {
			seen[r] = true
		}
		codes[code] = true
	}
	if len(seen) != len(alphabet) {
		t.Fatalf("3200 characters of codes used %d of the %d in the alphabet", len(seen), len(alphabet))
	}
	if len(codes) != 400 {
		t.Fatalf("400 codes hold %d distinct ones", len(codes))
	}
}

// The store keeps an outstanding setup code as an Argon2id hash, with the
// parameters and encoding of a password's (controller's ruling): a machine
// removed from the cluster keeps its copy of the store and the data key, and
// must not recover the code from it quickly.
func TestIssueSetupCodeStoresAnArgon2idHash(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	stored, err := f.node.keyring.OpenSecret(f.store.Store, secrets.SecretSetupCode)
	if err != nil {
		t.Fatal(err)
	}
	if !argon2idFormat.Match(stored) {
		t.Fatalf("the setup code's secret = %q, want %v", stored, argon2idFormat)
	}
	if ok, err := verifyPassword(string(stored), code); !ok || err != nil {
		t.Fatalf("verifyPassword(the stored hash, the code) = %v, %v; want true", ok, err)
	}
}

func TestLoginSetsStrictCookie(t *testing.T) {
	f := newFixture(t)
	c := f.login(t)

	if c.Name != SessionCookie || c.Value == "" {
		t.Fatalf("cookie %q = %q; want %q with a value", c.Name, c.Value, SessionCookie)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Fatalf("cookie HttpOnly %v, Secure %v, SameSite %v, Path %q; want HttpOnly, Secure, SameSite=Strict, Path /", c.HttpOnly, c.Secure, c.SameSite, c.Path)
	}
	if want := start.Add(SessionLifetime); !c.Expires.Equal(want) || c.MaxAge != int(SessionLifetime/time.Second) {
		t.Fatalf("cookie Expires %v, MaxAge %d; want %v, %d", c.Expires, c.MaxAge, want, int(SessionLifetime/time.Second))
	}
	for _, attr := range []string{"HttpOnly", "Secure", "SameSite=Strict"} {
		if !strings.Contains(c.String(), attr) {
			t.Fatalf("Set-Cookie %q lacks %s", c.String(), attr)
		}
	}

	p, err := f.svc.Authenticate(cookieHeader(c))
	if err != nil || p != (Principal{Session: true}) {
		t.Fatalf("Authenticate(session cookie) = %+v, %v; want a session", p, err)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "correct horse")

	c, err := f.svc.Login("battery staple", addrA)
	wantErr(t, "Login with a wrong password", err, ErrBadPassword)
	if c != nil {
		t.Fatalf("Login with a wrong password set a cookie %v", c)
	}
	if sessions, err := records.Sessions(f.store.Store); err != nil || len(sessions) != 0 {
		t.Fatalf("sessions after a failed login = %v, %v; want none", sessions, err)
	}

	// The failure slows its address down; another address may try at once.
	_, err = f.svc.Login("correct horse", addrA)
	wantErr(t, "Login from the same address at once", err, ErrRateLimited)
	if _, err := f.svc.Login("correct horse", addrB); err != nil {
		t.Fatalf("Login from another address = %v", err)
	}
	f.clock.Advance(time.Second)
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login from the same address a second later = %v", err)
	}
}

// With no admin password, a login is refused with an error that says how to
// get one, never as a wrong password.
func TestLoginWithNoPassword(t *testing.T) {
	f := newFixture(t)
	f.issueCode(t)
	_, err := f.svc.Login("anything", addrA)
	wantNoPassword(t, "Login", err)
	wantNoPassword(t, "ChangePassword", f.svc.ChangePassword("anything", "something else", addrA))
	// It is not a failed attempt: the address need not wait.
	_, err = f.svc.Login("anything", addrA)
	wantNoPassword(t, "Login again", err)
}

// A registry client sends the admin password with each call it makes,
// several at once: a wrong one is refused, and slows its address down, as
// at Login; the right one is hashed once, however many calls carry it at
// once, and taken without a hash from then on, until the password changes.
func TestCheckAdminPassword(t *testing.T) {
	f := newFixture(t)
	wantNoPassword(t, "CheckAdminPassword", f.svc.CheckAdminPassword("anything", addrA))
	f.setPassword(t, "correct horse")
	var hashed atomic.Int32
	f.svc.credentialChecked = func() { hashed.Add(1) }

	wantErr(t, "CheckAdminPassword with a wrong password", f.svc.CheckAdminPassword("battery staple", addrA), ErrBadPassword)
	wantErr(t, "CheckAdminPassword from the same address at once", f.svc.CheckAdminPassword("correct horse", addrA), ErrRateLimited)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- f.svc.CheckAdminPassword("correct horse", addrB) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("CheckAdminPassword of the right password, 8 at once = %v", err)
		}
	}
	if n := hashed.Load(); n != 1 {
		t.Fatalf("8 checks of the right password at once ran %d hashes, want 1", n)
	}
	for _, addr := range []string{addrA, addrB, addrC} {
		if err := f.svc.CheckAdminPassword("correct horse", addr); err != nil {
			t.Fatalf("CheckAdminPassword of the right password from %s = %v", addr, err)
		}
	}
	if n := hashed.Load(); n != 1 {
		t.Fatalf("checks of the right password once it matched ran %d hashes, want still 1", n)
	}
	wantErr(t, "CheckAdminPassword of another wrong password", f.svc.CheckAdminPassword("battery staple!", addrC), ErrBadPassword)

	f.clock.Advance(time.Minute)
	if err := f.svc.ChangePassword("correct horse", "new password", addrB); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Second)
	wantErr(t, "CheckAdminPassword of the old password", f.svc.CheckAdminPassword("correct horse", addrB), ErrBadPassword)
	f.clock.Advance(time.Minute)
	if err := f.svc.CheckAdminPassword("new password", addrB); err != nil {
		t.Fatalf("CheckAdminPassword of the new password = %v", err)
	}
}

func wantNoPassword(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrSetupNeeded) || errors.Is(err, ErrBadPassword) || !strings.Contains(err.Error(), "Set password banner") {
		t.Fatalf("%s with no admin password = %v; want ErrSetupNeeded, saying to set one from the page's Set password banner", what, err)
	}
}

func TestSessionExpiresAfter30Days(t *testing.T) {
	f := newFixture(t)
	h := cookieHeader(f.login(t))

	f.clock.Advance(29*24*time.Hour + 23*time.Hour)
	if _, err := f.svc.Authenticate(h); err != nil {
		t.Fatalf("Authenticate at 29 days 23 hours = %v", err)
	}
	f.clock.Advance(time.Hour + time.Second)
	_, err := f.svc.Authenticate(h)
	wantErr(t, "Authenticate at 30 days and 1 second", err, ErrUnauthenticated)
}

func TestLogoutInvalidatesSession(t *testing.T) {
	f := newFixture(t)
	gone := f.login(t)
	kept, err := f.svc.Login("correct horse", addrB)
	if err != nil {
		t.Fatal(err)
	}

	cleared, err := f.svc.Logout(gone.Value)
	if err != nil {
		t.Fatalf("Logout = %v", err)
	}
	// The cookie Logout returns clears the session's from the browser: the
	// same cookie, by its name, path and attributes, with no value, expired.
	if cleared.Name != SessionCookie || cleared.Value != "" || cleared.MaxAge >= 0 ||
		cleared.Path != gone.Path || cleared.HttpOnly != gone.HttpOnly || cleared.Secure != gone.Secure || cleared.SameSite != gone.SameSite {
		t.Fatalf("Logout's cookie = %v; want %s, empty, expired, with the attributes of %v", cleared, SessionCookie, gone)
	}
	_, err = f.svc.Authenticate(cookieHeader(gone))
	wantErr(t, "Authenticate after Logout", err, ErrUnauthenticated)
	_, err = f.svc.Logout(gone.Value)
	wantErr(t, "Logout again", err, ErrUnauthenticated)
	if _, err := f.svc.Authenticate(cookieHeader(kept)); err != nil {
		t.Fatalf("Authenticate with another session = %v", err)
	}
}

func TestSweepSessionsDeletesExpiredSessions(t *testing.T) {
	f := newFixture(t)
	old := f.login(t)
	f.clock.Advance(15 * 24 * time.Hour)
	young, err := f.svc.Login("correct horse", addrA)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(15 * 24 * time.Hour) // old has just expired

	if err := f.svc.SweepSessions(); err != nil {
		t.Fatalf("SweepSessions = %v", err)
	}
	sessions, err := records.Sessions(f.store.Store)
	youngSum := sha256.Sum256([]byte(young.Value))
	if err != nil || len(sessions) != 1 || !bytes.Equal(sessions[0].GetSha256(), youngSum[:]) {
		t.Fatalf("sessions after the sweep = %v, %v; want only the young one", sessions, err)
	}
	if _, ok, err := f.store.Store.Get(store.Key{Kind: store.KindSession, ID: records.SessionID(sha256Of(old.Value))}); ok || err != nil {
		t.Fatalf("the expired session is still stored: %v, %v", ok, err)
	}
	if _, err := f.svc.Authenticate(cookieHeader(young)); err != nil {
		t.Fatalf("Authenticate with the young session = %v", err)
	}
}

func sha256Of(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func TestScopeAllows(t *testing.T) {
	for _, tc := range []struct {
		have               Scope
		read, write, shell bool
	}{
		{ScopeRead, true, false, false},
		{ScopeWrite, true, true, false},
		{ScopeShell, false, false, true},
		{Scope(0), false, false, false},
	} {
		for need, want := range map[Scope]bool{ScopeRead: tc.read, ScopeWrite: tc.write, ScopeShell: tc.shell} {
			if got := tc.have.Allows(need); got != want {
				t.Errorf("%v.Allows(%v) = %v, want %v", tc.have, need, got, want)
			}
		}
	}
	session := Principal{Session: true}
	for _, need := range []Scope{ScopeRead, ScopeWrite, ScopeShell} {
		if !session.Allows(need) {
			t.Errorf("a session does not allow %v", need)
		}
	}
}

func TestTokenScopes(t *testing.T) {
	f := newFixture(t)
	read, readRec := f.createToken(t, "dashboard", ScopeRead)
	write, writeRec := f.createToken(t, "laptop", ScopeWrite)

	if readRec.GetName() != "dashboard" || readRec.GetScope() != records.ScopeRead || !readRec.GetCreated().AsTime().Equal(start) || !bytes.Equal(readRec.GetSha256(), sha256Of(read)) {
		t.Fatalf("the read token's record = %v", readRec)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(readRec.GetId()) || readRec.GetId() == writeRec.GetId() {
		t.Fatalf("token IDs %q and %q; want two different IDs of 16 lowercase hex digits", readRec.GetId(), writeRec.GetId())
	}

	p, err := f.svc.Authenticate(bearerHeader(read))
	if err != nil || p != (Principal{Scope: ScopeRead, TokenID: readRec.GetId()}) {
		t.Fatalf("Authenticate(read token) = %+v, %v", p, err)
	}
	if p.Allows(ScopeWrite) || !p.Allows(ScopeRead) {
		t.Fatalf("a read token allows write %v, read %v; want only read", p.Allows(ScopeWrite), p.Allows(ScopeRead))
	}

	p, err = f.svc.Authenticate(bearerHeader(write))
	if err != nil || p != (Principal{Scope: ScopeWrite, TokenID: writeRec.GetId()}) {
		t.Fatalf("Authenticate(write token) = %+v, %v", p, err)
	}
	if !p.Allows(ScopeRead) || !p.Allows(ScopeWrite) || p.Allows(ScopeShell) {
		t.Fatalf("a write token allows read %v, write %v, shell %v; want read and write", p.Allows(ScopeRead), p.Allows(ScopeWrite), p.Allows(ScopeShell))
	}
}

// Each scope has one name, as a token record holds it, and one TokenScope, as
// the public API calls it; the three convert both ways.
func TestScopeNamesAndTokenScopes(t *testing.T) {
	for _, s := range []Scope{ScopeRead, ScopeWrite, ScopeShell} {
		if named, err := ScopeNamed(s.String()); err != nil || named != s {
			t.Errorf("ScopeNamed(%q) = %v, %v; want %v", s.String(), named, err, s)
		}
		if of, ok := ScopeOf(s.TokenScope()); !ok || of != s {
			t.Errorf("ScopeOf(%v) = %v, %v; want %v", s.TokenScope(), of, ok, s)
		}
	}
	if s, ok := ScopeOf(pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED); ok {
		t.Errorf("ScopeOf(UNSPECIFIED) = %v, true; want no scope", s)
	}
	if s, err := ScopeNamed("admin"); err == nil {
		t.Errorf("ScopeNamed(\"admin\") = %v, nil; want an error", s)
	}
	if got := Scope(0).TokenScope(); got != pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED {
		t.Errorf("Scope(0).TokenScope() = %v, want UNSPECIFIED", got)
	}
}

func TestCreateTokenRefusesWhatCheckRefuses(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.svc.CreateToken(strings.Repeat("a", 65), ScopeRead); err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("CreateToken with a name of 65 bytes = %v; want an error about its name", err)
	}
	if _, _, err := f.svc.CreateToken("laptop", Scope(0)); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("CreateToken with no scope = %v; want an error about its scope", err)
	}
	if tokens, err := records.Tokens(f.store.Store); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens = %v, %v; want none", tokens, err)
	}
}

func TestRevokedTokenRejected(t *testing.T) {
	f := newFixture(t)
	revoked, rec := f.createToken(t, "old laptop", ScopeWrite)
	kept, _ := f.createToken(t, "new laptop", ScopeWrite)

	if err := f.svc.RevokeToken(rec.GetId()); err != nil {
		t.Fatalf("RevokeToken = %v", err)
	}
	_, err := f.svc.Authenticate(bearerHeader(revoked))
	wantErr(t, "Authenticate with a revoked token", err, ErrUnauthenticated)
	wantErr(t, "RevokeToken again", f.svc.RevokeToken(rec.GetId()), ErrUnknownToken)
	wantErr(t, "RevokeToken of an ID no token has", f.svc.RevokeToken("0000000000000000"), ErrUnknownToken)
	if _, err := f.svc.Authenticate(bearerHeader(kept)); err != nil {
		t.Fatalf("Authenticate with another token = %v", err)
	}
}

// The store holds the SHA-256 of each session ID and token, never the
// session ID or token itself, in any record's value or ID.
func TestTokenPlainNeverStored(t *testing.T) {
	f := newFixture(t)
	token, _ := f.createToken(t, "laptop", ScopeWrite)
	session := f.login(t).Value

	digest, err := f.store.Store.Digest()
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{token, session} {
		raw, err := base64.RawURLEncoding.DecodeString(plain)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range digest {
			r, _, err := f.store.Store.Lookup(d.Key)
			if err != nil {
				t.Fatal(err)
			}
			for what, s := range map[string][]byte{"the plaintext": []byte(plain), "its bytes": raw, "its bytes in hex": []byte(hex.EncodeToString(raw))} {
				if bytes.Contains(r.Value, s) || strings.Contains(r.Key.ID, string(s)) {
					t.Errorf("record %s/%s holds %s of a credential", r.Key.Kind, r.Key.ID, what)
				}
			}
		}
	}
}

func TestAuthenticateRefusesWhatIsNoCredential(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	token, _ := f.createToken(t, "laptop", ScopeWrite)
	both := cookieHeader(cookie)
	both.Set("Authorization", "Bearer "+token)

	for name, h := range map[string]http.Header{
		"no credential":          {},
		"an unknown session":     cookieHeader(&http.Cookie{Name: SessionCookie, Value: "not-a-session"}),
		"an unknown token":       bearerHeader("not-a-token"),
		"a Basic authorization":  {"Authorization": {"Basic dXNlcjpwYXNz"}},
		"a Bearer with no token": {"Authorization": {"Bearer "}},
		"a session and a token":  both,
		"a token with no scheme": {"Authorization": {token}},
		"another cookie only":    cookieHeader(&http.Cookie{Name: "other", Value: cookie.Value}),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := f.svc.Authenticate(h)
			if !errors.Is(err, ErrUnauthenticated) || p != (Principal{}) {
				t.Fatalf("Authenticate = %+v, %v; want ErrUnauthenticated", p, err)
			}
		})
	}

	// The scheme is case-insensitive (RFC 9110, section 11.1).
	if _, err := f.svc.Authenticate(http.Header{"Authorization": {"bearer " + token}}); err != nil {
		t.Fatalf("Authenticate with a lower-case scheme = %v", err)
	}
}

func TestChangePassword(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "old password")

	wantErr(t, "ChangePassword with a wrong old password", f.svc.ChangePassword("wrong", "new password", addrA), ErrBadPassword)
	if err := f.svc.ChangePassword("old password", "new password", addrB); err != nil {
		t.Fatalf("ChangePassword = %v", err)
	}
	f.clock.Advance(time.Second) // out of the overall limit's window
	if _, err := f.svc.Login("new password", addrB); err != nil {
		t.Fatalf("Login with the new password = %v", err)
	}
	_, err := f.svc.Login("old password", addrC)
	wantErr(t, "Login with the old password", err, ErrBadPassword)
}

// ChangePassword refuses a new password outside the bounds before it checks
// the old one: the refusal is not a failed attempt, so the address need not
// wait.
func TestChangePasswordPasswordLength(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "old password")
	for name, password := range map[string]string{"7 code points": tooShortPassword, "1025 bytes": tooLongPassword, "no password": ""} {
		wantErr(t, "ChangePassword to "+name, f.svc.ChangePassword("old password", password, addrA), ErrPasswordLength)
		wantErr(t, "ChangePassword with a wrong old password to "+name, f.svc.ChangePassword("wrong", password, addrA), ErrPasswordLength)
	}
	if err := f.svc.ChangePassword("old password", shortestPassword, addrA); err != nil {
		t.Fatalf("ChangePassword to 8 code points = %v", err)
	}
	if err := f.svc.ChangePassword(shortestPassword, longestPassword, addrA); err != nil {
		t.Fatalf("ChangePassword to 1024 bytes = %v", err)
	}
	if _, err := f.svc.Login(longestPassword, addrA); err != nil {
		t.Fatalf("Login with the 1024-byte password = %v", err)
	}
}

// Login does not apply the bounds of a new password (controller's ruling): a
// password is right or wrong, whatever its length.
func TestLoginDoesNotCheckPasswordLength(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "short")
	if _, err := f.svc.Login("short", addrA); err != nil {
		t.Fatalf("Login with a stored 5-character password = %v", err)
	}
	_, err := f.svc.Login(tooLongPassword, addrB)
	wantErr(t, "Login with a wrong 1025-byte password", err, ErrBadPassword)
}

// A wrong old password counts as a failure for its address, as a wrong
// password to Login does (controller's ruling).
func TestChangePasswordWithWrongOldPasswordsIsRateLimited(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "old password")

	wantErr(t, "ChangePassword with a wrong old password", f.svc.ChangePassword("wrong", "new password", addrA), ErrBadPassword)
	wantErr(t, "ChangePassword from the same address at once", f.svc.ChangePassword("wrong again", "new password", addrA), ErrRateLimited)
	f.clock.Advance(time.Second)
	wantErr(t, "ChangePassword with a second wrong old password", f.svc.ChangePassword("wrong again", "new password", addrA), ErrBadPassword)
	f.clock.Advance(time.Second) // the wait after a second failure is 2 seconds
	wantErr(t, "ChangePassword a second after the second failure", f.svc.ChangePassword("old password", "new password", addrA), ErrRateLimited)
	if err := f.svc.ChangePassword("old password", "new password", addrB); err != nil {
		t.Fatalf("ChangePassword from another address = %v", err)
	}
}

// A change of the admin password ends every session, which the old password
// may have begun, and leaves API tokens valid: each is revoked on its own
// (controller's ruling).
func TestChangePasswordEndsSessionsNotTokens(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	token, _ := f.createToken(t, "laptop", ScopeWrite)

	if err := f.svc.ChangePassword("correct horse", "battery staple", addrA); err != nil {
		t.Fatalf("ChangePassword = %v", err)
	}
	wantSessionEndedTokenKept(t, f, cookie, token)
}

// Completing a reset ends every session, and leaves API tokens valid
// (controller's ruling).
func TestCompletingAResetEndsSessionsNotTokens(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	token, _ := f.createToken(t, "laptop", ScopeWrite)

	code := f.issueCode(t)
	if _, err := f.svc.Authenticate(cookieHeader(cookie)); err != nil {
		t.Fatalf("Authenticate with a session while a reset is outstanding = %v", err)
	}
	if err := f.svc.CompleteSetup(code, "battery staple", addrA); err != nil {
		t.Fatalf("CompleteSetup = %v", err)
	}
	wantSessionEndedTokenKept(t, f, cookie, token)
}

// A Login that has checked the old password when a ChangePassword replaces
// it begins no session: the session would outlive the change that ended every
// other (controller's ruling). The hook runs the change at that moment, so the
// order is fixed, not left to timing.
func TestLoginRefusedWhenThePasswordChangesWhileItIsChecked(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "old password")
	f.svc.credentialChecked = func() {
		f.svc.credentialChecked = nil
		if err := f.svc.ChangePassword("old password", "new password", addrB); err != nil {
			t.Fatalf("ChangePassword while Login checks = %v", err)
		}
	}

	c, err := f.svc.Login("old password", addrA)
	wantErr(t, "Login with the password a ChangePassword replaced as it was checked", err, ErrBadPassword)
	if c != nil {
		t.Fatalf("the refused Login set a cookie %v", c)
	}
	if sessions, err := records.Sessions(f.store.Store); err != nil || len(sessions) != 0 {
		t.Fatalf("sessions after the refused Login = %v, %v; want none", sessions, err)
	}
	// The password was right when it was checked: the address need not wait.
	if _, err := f.svc.Login("new password", addrA); err != nil {
		t.Fatalf("Login with the new password = %v", err)
	}
}

// Of two ChangePasswords that both checked the old password, the second to
// write is refused, as a Login is: it would replace a password it never
// checked.
func TestChangePasswordRefusedWhenThePasswordChangesWhileItIsChecked(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "old password")
	f.svc.credentialChecked = func() {
		f.svc.credentialChecked = nil
		if err := f.svc.ChangePassword("old password", "new password", addrB); err != nil {
			t.Fatalf("ChangePassword while another checks = %v", err)
		}
	}

	err := f.svc.ChangePassword("old password", "newer password", addrA)
	wantErr(t, "ChangePassword from the password another replaced as it was checked", err, ErrBadPassword)
	if _, err := f.svc.Login("new password", addrA); err != nil {
		t.Fatalf("Login with the password the first change set = %v", err)
	}
	_, err = f.svc.Login("newer password", addrC)
	wantErr(t, "Login with the password of the refused change", err, ErrBadPassword)
}

// A setup code is single-use (controller's ruling). Of two CompleteSetups
// with the same code, interleaved so that the second has checked the code
// before the first writes, the second gets ErrSetupDone and writes nothing:
// only the first password logs in. The hook runs the first at the moment the
// second has checked the code, so the order is fixed, not left to timing.
func TestCompleteSetupWithACodeUsedWhileItIsChecked(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	f.svc.credentialChecked = func() {
		f.svc.credentialChecked = nil
		if err := f.svc.CompleteSetup(code, "first password", addrB); err != nil {
			t.Fatalf("the first CompleteSetup, while the second checks = %v", err)
		}
	}

	err := f.svc.CompleteSetup(code, "second password", addrA)
	wantErr(t, "the second CompleteSetup, with the code the first used as it was checked", err, ErrSetupDone)
	if strings.Contains(err.Error(), "no secret named") {
		t.Fatalf("the second CompleteSetup = %v; want ErrSetupDone, not the keyring's error", err)
	}
	if _, err := f.svc.Login("first password", addrA); err != nil {
		t.Fatalf("Login with the first password = %v", err)
	}
	_, err = f.svc.Login("second password", addrC)
	wantErr(t, "Login with the second password", err, ErrBadPassword)
}

// Of CompleteSetups made at once with the same code, one sets the password,
// and every other is refused as setup done, or as an attempt made while
// another was checked: never with an error of the store's or the keyring's,
// such as one saying the code's secret is missing (controller's ruling). It
// is a property of every interleaving, so it is checked over many.
func TestConcurrentCompleteSetupsWithOneCode(t *testing.T) {
	f := newFixture(t)
	for round := range 5 {
		f.clock.Advance(time.Second) // out of the overall limit's window
		code := f.issueCode(t)
		errs := make(chan error, 4)
		begin := make(chan struct{})
		for i := range cap(errs) {
			go func() {
				<-begin
				errs <- f.svc.CompleteSetup(code, "correct horse", fmt.Sprintf("198.51.100.%d", i))
			}()
		}
		close(begin)
		succeeded := 0
		for range cap(errs) {
			switch err := <-errs; {
			case err == nil:
				succeeded++
			case !errors.Is(err, ErrSetupDone) && !errors.Is(err, ErrRateLimited):
				t.Fatalf("round %d: CompleteSetup = %v; want success, ErrSetupDone or ErrRateLimited", round, err)
			}
		}
		if succeeded != 1 {
			t.Fatalf("round %d: %d CompleteSetups with one code succeeded, want 1", round, succeeded)
		}
	}
}

// A CompleteSetup whose code a newer reset replaced while it was checked gets
// ErrSetupDone and writes nothing, and the newer code stays outstanding
// (controller's ruling).
func TestCompleteSetupWithACodeReplacedWhileItIsChecked(t *testing.T) {
	f := newFixture(t)
	first := f.issueCode(t)
	var second string
	f.svc.credentialChecked = func() {
		f.svc.credentialChecked = nil
		second = f.issueCode(t)
	}

	err := f.svc.CompleteSetup(first, "first password", addrA)
	wantErr(t, "CompleteSetup with the code a reset replaced as it was checked", err, ErrSetupDone)
	_, err = f.svc.Login("first password", addrA)
	wantNoPassword(t, "Login after the refused CompleteSetup", err)
	wantSetupNeeded(t, f.svc, true)
	if err := f.svc.CompleteSetup(second, "second password", addrA); err != nil {
		t.Fatalf("CompleteSetup with the newer code = %v", err)
	}
	if _, err := f.svc.Login("second password", addrA); err != nil {
		t.Fatalf("Login with the second password = %v", err)
	}
}

// A change of the admin password ends every session before it stores the new
// hash, so a change that fails partway fails closed (controller's ruling).
// If ending the sessions fails, the password is unchanged, and the error is
// returned.
func TestChangePasswordThatCannotEndSessionsKeepsThePassword(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.node.fail = failSessionDeletes

	err := f.svc.ChangePassword("correct horse", "battery staple", addrA)
	wantErr(t, "ChangePassword whose session delete fails", err, errWriteFailed)
	f.node.fail = nil
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login with the unchanged password = %v", err)
	}
	_, err = f.svc.Login("battery staple", addrB)
	wantErr(t, "Login with the password of the failed change", err, ErrBadPassword)
}

// If storing the new hash fails after the sessions ended, they stay ended:
// the admin logs in again with the old password (controller's ruling).
func TestChangePasswordThatCannotStoreTheHashEndsSessions(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	f.node.fail = failAdminPasswordWrites

	err := f.svc.ChangePassword("correct horse", "battery staple", addrA)
	wantErr(t, "ChangePassword whose hash write fails", err, errWriteFailed)
	f.node.fail = nil
	_, err = f.svc.Authenticate(cookieHeader(cookie))
	wantErr(t, "Authenticate with a session begun before the failed change", err, ErrUnauthenticated)
	if sessions, err := records.Sessions(f.store.Store); err != nil || len(sessions) != 0 {
		t.Fatalf("sessions after the failed change = %v, %v; want none", sessions, err)
	}
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login with the unchanged password = %v", err)
	}
	_, err = f.svc.Login("battery staple", addrB)
	wantErr(t, "Login with the password of the failed change", err, ErrBadPassword)
}

// CompleteSetup sets the password through the same helper: a failed hash
// write leaves the sessions ended and the old password in place, and the
// code outstanding, so the same call can be made again.
func TestCompleteSetupThatCannotStoreTheHashCanBeRetried(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	code := f.issueCode(t)
	f.node.fail = failAdminPasswordWrites

	err := f.svc.CompleteSetup(code, "battery staple", addrA)
	wantErr(t, "CompleteSetup whose hash write fails", err, errWriteFailed)
	f.node.fail = nil
	_, err = f.svc.Authenticate(cookieHeader(cookie))
	wantErr(t, "Authenticate with a session begun before the failed setup", err, ErrUnauthenticated)
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login with the unchanged password = %v", err)
	}
	wantSetupNeeded(t, f.svc, true)
	f.clock.Advance(time.Second) // out of the overall limit's window
	if err := f.svc.CompleteSetup(code, "battery staple", addrA); err != nil {
		t.Fatalf("CompleteSetup again with the same code = %v", err)
	}
	if _, err := f.svc.Login("battery staple", addrA); err != nil {
		t.Fatalf("Login with the new password = %v", err)
	}
}

func wantSessionEndedTokenKept(t *testing.T, f *fixture, cookie *http.Cookie, token string) {
	t.Helper()
	_, err := f.svc.Authenticate(cookieHeader(cookie))
	wantErr(t, "Authenticate with a session begun before the change", err, ErrUnauthenticated)
	if sessions, err := records.Sessions(f.store.Store); err != nil || len(sessions) != 0 {
		t.Fatalf("sessions after the change = %v, %v; want none", sessions, err)
	}
	if _, err := f.svc.Authenticate(bearerHeader(token)); err != nil {
		t.Fatalf("Authenticate with a token made before the change = %v", err)
	}
}

// argon2idFormat is the form of every hash the package makes: Argon2id with
// 64 MiB, 2 passes and 2 lanes; a 16-byte salt and a 32-byte key.
var argon2idFormat = regexp.MustCompile(`^\$argon2id\$v=19\$m=65536,t=2,p=2\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)

func TestHashPassword(t *testing.T) {
	encoded := hashPassword("correct horse")
	if !argon2idFormat.MatchString(encoded) {
		t.Fatalf("hashPassword = %q, want %v", encoded, argon2idFormat)
	}
	for password, want := range map[string]bool{"correct horse": true, "correct horse ": false, "": false} {
		if got, err := verifyPassword(encoded, password); err != nil || got != want {
			t.Errorf("verifyPassword(%q) = %v, %v; want %v", password, got, err, want)
		}
	}
	if again := hashPassword("correct horse"); again == encoded {
		t.Fatalf("a second hash of the same password = %q; want another salt", again)
	}
}

// The bounds of a new password are at least 8 code points and at most 1024
// bytes (controller's ruling), and the refusal names the rule.
func TestCheckPasswordLength(t *testing.T) {
	for name, password := range map[string]string{"7 code points": tooShortPassword, "1025 bytes": tooLongPassword, "no password": ""} {
		err := checkPasswordLength(password)
		wantErr(t, "checkPasswordLength of "+name, err, ErrPasswordLength)
		if !strings.Contains(err.Error(), "at least 8 characters") || !strings.Contains(err.Error(), "at most 1024 bytes") {
			t.Fatalf("checkPasswordLength of %s = %v, want an error naming the rule", name, err)
		}
	}
	for name, password := range map[string]string{"8 code points": shortestPassword, "1024 bytes": longestPassword} {
		if err := checkPasswordLength(password); err != nil {
			t.Fatalf("checkPasswordLength of %s = %v", name, err)
		}
	}
}

// verifyPassword reads the parameters from the hash, so a hash made with
// other parameters still verifies.
func TestVerifyPasswordReadsParametersFromTheHash(t *testing.T) {
	encoded := cheapHash("correct horse")
	if !strings.Contains(encoded, "$m=8,t=1,p=1$") {
		t.Fatalf("cheapHash = %q", encoded)
	}
	for password, want := range map[string]bool{"correct horse": true, "battery staple": false} {
		if got, err := verifyPassword(encoded, password); err != nil || got != want {
			t.Errorf("verifyPassword(%q) = %v, %v; want %v", password, got, err, want)
		}
	}
}

func TestVerifyPasswordRefusesAMalformedHash(t *testing.T) {
	valid := cheapHash("pw")
	fields := strings.Split(valid, "$") // "", "argon2id", "v=19", "m=8,t=1,p=1", salt, key
	with := func(i int, value string) string {
		f := append([]string(nil), fields...)
		f[i] = value
		return strings.Join(f, "$")
	}
	for name, encoded := range map[string]string{
		"empty":                      "",
		"argon2i":                    with(1, "argon2i"),
		"version 16":                 with(2, "v=16"),
		"no lanes":                   with(3, "m=8,t=1"),
		"a parameter with a 0 first": with(3, "m=08,t=1,p=1"),
		"parameters out of order":    with(3, "t=1,m=8,p=1"),
		"no passes":                  with(3, "m=8,t=0,p=1"),
		"no lanes, as 0":             with(3, "m=8,t=1,p=0"),
		"256 lanes":                  with(3, "m=8,t=1,p=256"),
		"a salt that is not base64":  with(4, "!!!!"),
		"no salt":                    with(4, ""),
		"no key":                     with(5, ""),
		"a padded key":               with(5, fields[5]+"="),
		"an extra field":             valid + "$x",
	} {
		t.Run(name, func(t *testing.T) {
			ok, err := verifyPassword(encoded, "pw")
			if err == nil || ok {
				t.Fatalf("verifyPassword(%q) = %v, %v; want an error", encoded, ok, err)
			}
			// The hash is part of a system secret, and its salt and key are
			// derived from the password: the error names a field and its
			// length, never what the field holds (controller's ruling).
			for i, field := range strings.Split(encoded, "$") {
				if i >= 2 && len(field) >= 4 && strings.Contains(err.Error(), field) {
					t.Fatalf("verifyPassword's error %q quotes the field %q of the hash", err, field)
				}
			}
		})
	}
}

func TestNewOpaque(t *testing.T) {
	plain, sum := newOpaque()
	raw, err := base64.RawURLEncoding.DecodeString(plain)
	if err != nil || len(raw) != 32 {
		t.Fatalf("newOpaque = %q: %d bytes, %v; want 32 bytes in unpadded base64url", plain, len(raw), err)
	}
	if sum != sha256.Sum256([]byte(plain)) {
		t.Fatalf("newOpaque's sum is not the SHA-256 of %q", plain)
	}
	if other, _ := newOpaque(); other == plain {
		t.Fatalf("two opaque credentials are both %q", plain)
	}
}

func TestLimiterBacksOffPerAddress(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)
	for range 3 {
		l.Fail(addrA)
	}
	// After 3 failures the delay is 4 seconds: 1, doubled twice.
	if l.Allow(addrA) {
		t.Fatal("Allow after 3 failures = true")
	}
	if !l.Allow(addrB) {
		t.Fatal("Allow for another address = false")
	}
	c.Advance(4*time.Second - time.Nanosecond)
	if l.Allow(addrA) {
		t.Fatal("Allow just before the delay passes = true")
	}
	c.Advance(time.Nanosecond)
	if !l.Allow(addrA) {
		t.Fatal("Allow once the delay passes = false")
	}
}

func TestLimiterDelayDoublesToFiveMinutes(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)
	for _, delay := range []time.Duration{1, 2, 4, 8, 16, 32, 64, 128, 256, 300, 300} {
		delay *= time.Second
		l.Fail(addrA)
		c.Advance(delay - time.Nanosecond)
		if l.Allow(addrA) {
			t.Fatalf("Allow before a delay of %v passes = true", delay)
		}
		c.Advance(time.Nanosecond)
		if !l.Allow(addrA) {
			t.Fatalf("Allow once a delay of %v passes = false", delay)
		}
	}
}

func TestLimiterSucceedForgetsFailures(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)
	for range 3 {
		l.Fail(addrA)
	}
	c.Advance(4 * time.Second)
	l.Succeed(addrA)
	l.Fail(addrA)
	c.Advance(time.Second)
	if !l.Allow(addrA) {
		t.Fatal("Allow a second after a failure that follows a success = false")
	}
}

// An address that has not failed for an hour starts again from no failures,
// and the limiter no longer holds it.
func TestLimiterForgetsOldFailures(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)
	for range 3 {
		l.Fail(addrA)
	}
	c.Advance(time.Hour)
	l.Fail(addrB)
	if _, held := l.addrs[addrA]; held || len(l.addrs) != 1 {
		t.Fatalf("the limiter holds %d addresses, %s among them: %v; want only %s", len(l.addrs), addrA, held, addrB)
	}
	l.Fail(addrA)
	c.Advance(time.Second)
	if !l.Allow(addrA) {
		t.Fatal("Allow a second after the first failure in an hour = false")
	}
}

// An address has at most one attempt in flight (controller's ruling): Allow
// reserves it, and Fail, Succeed or Release ends it. So an address's wait
// after a failure holds even for attempts made at once.
func TestLimiterOneAttemptInFlightPerAddress(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)

	var allowed atomic.Int32
	var wg sync.WaitGroup
	begin := make(chan struct{})
	for range 2 {
		wg.Go(func() {
			<-begin
			if l.Allow(addrA) {
				allowed.Add(1)
			}
		})
	}
	close(begin)
	wg.Wait()
	if n := allowed.Load(); n != 1 {
		t.Fatalf("two attempts at once from one address: %d allowed, want 1", n)
	}
	if !l.Allow(addrB) {
		t.Fatal("Allow for another address while the first has an attempt in flight = false")
	}

	l.Fail(addrA) // ends the attempt; the address now waits a second
	if l.Allow(addrA) {
		t.Fatal("Allow during the wait after a failure = true")
	}
	c.Advance(time.Second)
	if !l.Allow(addrA) {
		t.Fatal("Allow once the wait passes = false")
	}
	l.Succeed(addrA)
	if !l.Allow(addrA) {
		t.Fatal("Allow after a success = false")
	}
	l.Release(addrA) // the attempt could not be checked: neither failure nor success
	if !l.Allow(addrA) {
		t.Fatal("Allow after a release = false")
	}
	if l.Allow(addrA) {
		t.Fatal("Allow while the address has an attempt in flight = true")
	}
}

func TestLimiterGlobalCap(t *testing.T) {
	c := clock.NewFake(start)
	l := newLimiter(c)
	l.Fail(addrA)
	if l.Allow(addrA) { // refused by its delay: it uses none of the five
		t.Fatal("Allow during a delay = true")
	}
	for i := range 5 {
		if !l.Allow(fmt.Sprintf("198.51.100.%d", i)) {
			t.Fatalf("attempt %d in a second refused", i+1)
		}
	}
	if l.Allow(addrB) {
		t.Fatal("a sixth attempt in a second allowed")
	}
	c.Advance(time.Second - time.Nanosecond)
	if l.Allow(addrB) {
		t.Fatal("a sixth attempt within a second of the first allowed")
	}
	c.Advance(time.Nanosecond)
	if !l.Allow(addrB) {
		t.Fatal("an attempt a second after the first refused")
	}
}

// While one hash runs, every attempt from the network that would hash is
// refused at once: a login, the completion of setup, and a change of
// password.
func TestOnePasswordHashAtATime(t *testing.T) {
	f := newFixture(t)
	code := f.issueCode(t)
	f.setPassword(t, "correct horse")

	release := f.holdGate(t)
	_, err := f.svc.Login("correct horse", addrA)
	wantBusy(t, "Login", err)
	wantBusy(t, "CompleteSetup", f.svc.CompleteSetup(code, "battery staple", addrB))
	wantBusy(t, "ChangePassword", f.svc.ChangePassword("correct horse", "battery staple", addrC))
	release()

	// The attempts refused while the gate was held were released, neither
	// failed nor left in flight: their addresses may try again at once.
	if _, err := f.svc.Login("correct horse", addrA); err != nil {
		t.Fatalf("Login once the hash is done, from the address refused while it ran = %v", err)
	}
}

// SetFirstPassword, which anyone may call with no credential and which no
// limiter guards, runs no hash once a password is set: it is ErrPasswordSet
// at once. So it never takes the hashGate's one slot, and a flood of such
// calls cannot keep the admin's logins refused as rate limited. While
// another hash holds the slot it is still ErrPasswordSet: it never asked for
// the slot.
func TestSetFirstPasswordRunsNoHashOnceAPasswordIsSet(t *testing.T) {
	f := newFixture(t)
	f.setPassword(t, "correct horse")
	f.holdGate(t)
	wantErr(t, "SetFirstPassword with a password set, while another hash runs", f.svc.SetFirstPassword("battery staple"), ErrPasswordSet)
}

// IssueSetupCode, a local call that only root makes (homestead
// reset-password), is not refused while another hash runs, so no
// flood of logins can lock the admin out: it waits for that hash, and then
// issues its code. A login meanwhile is still refused at once.
func TestIssueSetupCodeWaitsForTheHashUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		f.setPassword(t, "correct horse")
		release := f.holdGate(t)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var code string
		issued := make(chan error, 1)
		go func() {
			var err error
			code, err = f.svc.IssueSetupCode(ctx)
			issued <- err
		}()
		synctest.Wait()
		select {
		case err := <-issued:
			t.Fatalf("IssueSetupCode while another hash runs = %v; want it to wait for that hash", err)
		default:
		}
		_, err := f.svc.Login("correct horse", addrA)
		wantBusy(t, "Login while IssueSetupCode waits", err)

		release()
		if err := <-issued; err != nil {
			t.Fatalf("IssueSetupCode once the hash under way is done = %v", err)
		}
		if err := f.svc.CompleteSetup(code, "battery staple", addrB); err != nil {
			t.Fatalf("CompleteSetup with the code IssueSetupCode issued after its wait = %v", err)
		}
	})
}

// IssueSetupCode waits for the hash under way only while its context lasts:
// once the context ends, it returns the context's error and issues no code.
// A context that has ended already is refused at once, even with no hash
// under way.
func TestIssueSetupCodeWaitsOnlyWhileItsContextLasts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		release := f.holdGate(t)

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := f.svc.IssueSetupCode(ctx) // the bubble's clock passes the deadline as it waits
		wantErr(t, "IssueSetupCode whose context's deadline passes as it waits", err, context.DeadlineExceeded)

		ended, end := context.WithCancel(context.Background())
		end()
		_, err = f.svc.IssueSetupCode(ended)
		wantErr(t, "IssueSetupCode with a context that ended, while another hash runs", err, context.Canceled)
		release()
		_, err = f.svc.IssueSetupCode(ended)
		wantErr(t, "IssueSetupCode with a context that ended, with no hash under way", err, context.Canceled)

		wantSetupNeeded(t, f.svc, false)
	})
}

// A Service reads its node's store only through the node (Node.WithStore),
// at each call, so it never uses a store its node no longer holds, as after
// a demotion: every call fails with the node's error.
func TestServiceOnANodeThatHoldsNoStore(t *testing.T) {
	f := newFixture(t)
	cookie := f.login(t)
	token, rec := f.createToken(t, "ci", ScopeRead)
	code := f.issueCode(t)
	f.node.released = true

	for name, call := range map[string]func() error{
		"Authenticate with a session": func() error { _, err := f.svc.Authenticate(cookieHeader(cookie)); return err },
		"Authenticate with a token":   func() error { _, err := f.svc.Authenticate(bearerHeader(token)); return err },
		"SetupNeeded":                 func() error { _, err := f.svc.SetupNeeded(); return err },
		"IssueSetupCode":              func() error { _, err := f.svc.IssueSetupCode(t.Context()); return err },
		"CompleteSetup":               func() error { return f.svc.CompleteSetup(code, "battery staple", addrA) },
		"Login":                       func() error { _, err := f.svc.Login("correct horse", addrA); return err },
		"ChangePassword":              func() error { return f.svc.ChangePassword("correct horse", "battery staple", addrA) },
		"Logout":                      func() error { _, err := f.svc.Logout(cookie.Value); return err },
		"SweepSessions":               func() error { return f.svc.SweepSessions() },
		"CreateToken":                 func() error { _, _, err := f.svc.CreateToken("other", ScopeRead); return err },
		"RevokeToken":                 func() error { return f.svc.RevokeToken(rec.GetId()) },
	} {
		wantErr(t, name+" on a node that holds no store", call(), errNoStore)
	}
}

// wantBusy fails unless err refuses what was asked because another password
// is being checked.
func wantBusy(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrRateLimited) || !strings.Contains(err.Error(), "another login is being checked") {
		t.Fatalf("%s while another hash runs = %v; want ErrRateLimited saying another login is being checked", what, err)
	}
}

// Two logins at once cannot both be hashing: the second is refused at once
// with ErrRateLimited.
func TestConcurrentLoginsCannotBothHash(t *testing.T) {
	f := newFixture(t)
	encoded := hashPassword("correct horse") // as slow to verify as a real one
	if err := f.svc.putSecret(secrets.SecretAdminPassword, []byte(encoded)); err != nil {
		t.Fatal(err)
	}
	// An attempt is conclusive if the first login is still hashing once the
	// second has returned: the first then held the gate throughout the
	// second's call, so the second must have been refused. A first login
	// that finishes sooner leaves the attempt inconclusive, and the test
	// tries again.
	for range 20 {
		f.clock.Advance(time.Second) // out of the overall limit's window
		first := make(chan error, 1)
		go func() {
			_, err := f.svc.Login("correct horse", addrA)
			first <- err
		}()
		if !hashingBegins(f.svc, first) {
			if err := <-first; err != nil {
				t.Fatalf("the first Login = %v", err)
			}
			continue
		}
		_, second := f.svc.Login("correct horse", addrB)
		conclusive := gateHeld(f.svc)
		if err := <-first; err != nil {
			t.Fatalf("the first Login = %v", err)
		}
		if conclusive {
			wantBusy(t, "a second Login", second)
			return
		}
	}
	t.Fatal("no attempt saw a second Login made while the first was hashing")
}

// hashingBegins waits until svc's gate is held, and reports true, or until
// the login that is to hold it ends first, and reports false. The login's
// result is then left on done.
func hashingBegins(svc *Service, done chan error) bool {
	for !gateHeld(svc) {
		select {
		case err := <-done:
			done <- err
			return false
		default:
			runtime.Gosched()
		}
	}
	return true
}
