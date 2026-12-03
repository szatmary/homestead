package joincode

import (
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

var sixDigits = regexp.MustCompile(`^[0-9]{6}$`)

func mustNonce(t *testing.T) Nonce {
	t.Helper()
	n, err := NewNonce()
	if err != nil {
		t.Fatalf("NewNonce: %v", err)
	}
	return n
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	rand.Read(b)
	return b
}

// sequence returns n bytes counting up from first.
func sequence(first byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = first + byte(i)
	}
	return b
}

// The expected values below were computed once by an independent
// implementation of the documented encodings. A change to a label, the field
// order, or the length prefixes changes them.
var (
	katNodeNonce   = Nonce(sequence(0, 32))
	katLeaderNonce = Nonce(sequence(32, 32))
	katCertPub     = append([]byte{4}, sequence(1, 64)...)
	katWrapPub     = sequence(100, 32)
	katFingerprint = strings.Repeat("0123456789abcdef", 4)
)

func TestCommitKnownAnswer(t *testing.T) {
	commit := Commit(katNodeNonce)
	if got, want := hex.EncodeToString(commit[:]), "ef38f9f6d4238eed1ad7e5f1b340a9aa0af4aa46e8d56bebdc8a04376ba6e0d4"; got != want {
		t.Fatalf("Commit = %s, want %s", got, want)
	}
}

func TestCodeKnownAnswer(t *testing.T) {
	if got := Code(katCertPub, katWrapPub, katFingerprint, katNodeNonce, katLeaderNonce); got != "248889" {
		t.Fatalf("Code = %s, want 248889", got)
	}
}

func TestCodeIsSixDigits(t *testing.T) {
	for i := 0; i < 200; i++ {
		code := Code(randomBytes(t, 65), randomBytes(t, 32), "ca-fingerprint", mustNonce(t), mustNonce(t))
		if !sixDigits.MatchString(code) {
			t.Fatalf("code %q is not six digits", code)
		}
	}
}

func TestCodeDeterministic(t *testing.T) {
	certPub, wrapPub := randomBytes(t, 65), randomBytes(t, 32)
	a, b := mustNonce(t), mustNonce(t)
	first := Code(certPub, wrapPub, "ca-fingerprint", a, b)
	second := Code(certPub, wrapPub, "ca-fingerprint", a, b)
	if first != second {
		t.Fatalf("same inputs gave %q then %q", first, second)
	}
}

func TestCodeChangesWithEachInput(t *testing.T) {
	const trials = 100
	type inputs struct {
		certPub, wrapPub []byte
		fingerprint      string
		nodeNonce        Nonce
		leaderNonce      Nonce
	}
	fresh := func() inputs {
		return inputs{
			randomBytes(t, 65), randomBytes(t, 32),
			string(randomBytes(t, 16)), mustNonce(t), mustNonce(t),
		}
	}
	code := func(in inputs) string {
		return Code(in.certPub, in.wrapPub, in.fingerprint, in.nodeNonce, in.leaderNonce)
	}
	variations := map[string]func(in *inputs){
		"nodeCertPub":   func(in *inputs) { in.certPub = randomBytes(t, 65) },
		"nodeWrapPub":   func(in *inputs) { in.wrapPub = randomBytes(t, 32) },
		"caFingerprint": func(in *inputs) { in.fingerprint = string(randomBytes(t, 16)) },
		"nodeNonce":     func(in *inputs) { in.nodeNonce = mustNonce(t) },
		"leaderNonce":   func(in *inputs) { in.leaderNonce = mustNonce(t) },
	}
	for name, vary := range variations {
		t.Run(name, func(t *testing.T) {
			differing := 0
			for i := 0; i < trials; i++ {
				original := fresh()
				changed := original
				vary(&changed)
				if code(original) != code(changed) {
					differing++
				}
			}
			if differing < 99 {
				t.Fatalf("varying %s changed the code in only %d of %d trials", name, differing, trials)
			}
		})
	}
}

func TestCodeLengthPrefixesPreventBoundaryShifts(t *testing.T) {
	a, b := mustNonce(t), mustNonce(t)
	first := Code([]byte{1, 2}, []byte{3}, "fp", a, b)
	second := Code([]byte{1}, []byte{2, 3}, "fp", a, b)
	if first == second {
		t.Fatalf("moving a byte between adjacent inputs left the code unchanged: %q", first)
	}
}

func TestVerifyRevealAcceptsMatchingNonce(t *testing.T) {
	n := mustNonce(t)
	if !VerifyReveal(Commit(n), n) {
		t.Fatal("VerifyReveal rejected the nonce that produced the commitment")
	}
}

func TestVerifyRevealRejectsOtherNonce(t *testing.T) {
	n, other := mustNonce(t), mustNonce(t)
	if VerifyReveal(Commit(n), other) {
		t.Fatal("VerifyReveal accepted a nonce that did not produce the commitment")
	}
}
