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
	katNodeNonce        = Nonce(sequence(0, 32))
	katLeaderNonce      = Nonce(sequence(32, 32))
	katCertPub          = append([]byte{4}, sequence(1, 64)...)
	katWrapPub          = sequence(100, 32)
	katWebPub           = append([]byte{4}, sequence(160, 64)...)
	katCAFingerprint    = strings.Repeat("0123456789abcdef", 4)
	katWebCAFingerprint = strings.Repeat("fedcba9876543210", 4)
)

// inputs are the inputs of Code.
type inputs struct {
	certPub, wrapPub, webPub        []byte
	caFingerprint, webCAFingerprint string
	nodeNonce, leaderNonce          Nonce
}

// randomInputs returns inputs with every field random. The keys have the
// sizes of real ones: the PKIX DER of an ML-DSA-65 key, an MLKEM768-X25519
// public key, and the PKIX DER of an ECDSA P-256 key.
func randomInputs(t *testing.T) inputs {
	t.Helper()
	return inputs{
		certPub: randomBytes(t, 1974), wrapPub: randomBytes(t, 1216), webPub: randomBytes(t, 91),
		caFingerprint: string(randomBytes(t, 16)), webCAFingerprint: string(randomBytes(t, 16)),
		nodeNonce: mustNonce(t), leaderNonce: mustNonce(t),
	}
}

func (in inputs) code() string {
	return Code(in.certPub, in.wrapPub, in.webPub, in.caFingerprint, in.webCAFingerprint, in.nodeNonce, in.leaderNonce)
}

func TestCommitKnownAnswer(t *testing.T) {
	commit := Commit(katNodeNonce)
	if got, want := hex.EncodeToString(commit[:]), "ef38f9f6d4238eed1ad7e5f1b340a9aa0af4aa46e8d56bebdc8a04376ba6e0d4"; got != want {
		t.Fatalf("Commit = %s, want %s", got, want)
	}
}

func TestCodeKnownAnswer(t *testing.T) {
	if got := Code(katCertPub, katWrapPub, katWebPub, katCAFingerprint, katWebCAFingerprint, katNodeNonce, katLeaderNonce); got != "427694" {
		t.Fatalf("Code = %s, want 427694", got)
	}
}

func TestCodeIsSixDigits(t *testing.T) {
	for i := 0; i < 200; i++ {
		if code := randomInputs(t).code(); !sixDigits.MatchString(code) {
			t.Fatalf("code %q is not six digits", code)
		}
	}
}

func TestCodeDeterministic(t *testing.T) {
	in := randomInputs(t)
	if first, second := in.code(), in.code(); first != second {
		t.Fatalf("same inputs gave %q then %q", first, second)
	}
}

func TestCodeChangesWithEachInput(t *testing.T) {
	const trials = 100
	variations := map[string]func(in *inputs){
		"nodeCertPub":      func(in *inputs) { in.certPub = randomBytes(t, len(in.certPub)) },
		"nodeWrapPub":      func(in *inputs) { in.wrapPub = randomBytes(t, len(in.wrapPub)) },
		"nodeWebPub":       func(in *inputs) { in.webPub = randomBytes(t, len(in.webPub)) },
		"caFingerprint":    func(in *inputs) { in.caFingerprint = string(randomBytes(t, 16)) },
		"webCAFingerprint": func(in *inputs) { in.webCAFingerprint = string(randomBytes(t, 16)) },
		"nodeNonce":        func(in *inputs) { in.nodeNonce = mustNonce(t) },
		"leaderNonce":      func(in *inputs) { in.leaderNonce = mustNonce(t) },
	}
	for name, vary := range variations {
		t.Run(name, func(t *testing.T) {
			differing := 0
			for i := 0; i < trials; i++ {
				original := randomInputs(t)
				changed := original
				vary(&changed)
				if original.code() != changed.code() {
					differing++
				}
			}
			if differing < 99 {
				t.Fatalf("varying %s changed the code in only %d of %d trials", name, differing, trials)
			}
		})
	}
}

// Moving a byte from the end of one input to the start of the next keeps the
// bytes hashed in a row the same; only the length prefixes tell them apart.
// The nonces have a fixed length, so no byte can move into or out of one.
func TestCodeLengthPrefixesPreventBoundaryShifts(t *testing.T) {
	for _, tc := range []struct {
		inputs string
		split  func(in *inputs, first, second []byte)
	}{
		{"nodeCertPub and nodeWrapPub", func(in *inputs, first, second []byte) { in.certPub, in.wrapPub = first, second }},
		{"nodeWrapPub and nodeWebPub", func(in *inputs, first, second []byte) { in.wrapPub, in.webPub = first, second }},
		{"nodeWebPub and caFingerprint", func(in *inputs, first, second []byte) { in.webPub, in.caFingerprint = first, string(second) }},
		{"caFingerprint and webCAFingerprint", func(in *inputs, first, second []byte) {
			in.caFingerprint, in.webCAFingerprint = string(first), string(second)
		}},
	} {
		t.Run(tc.inputs, func(t *testing.T) {
			before := randomInputs(t)
			tc.split(&before, []byte{1, 2}, []byte{3})
			after := before
			tc.split(&after, []byte{1}, []byte{2, 3})
			if before.code() == after.code() {
				t.Fatalf("moving a byte from %s left the code unchanged: %q", tc.inputs, before.code())
			}
		})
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
