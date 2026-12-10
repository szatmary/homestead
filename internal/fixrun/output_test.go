package fixrun

import "testing"

func TestOutputLimit(t *testing.T) {
	dir := t.TempDir()
	// é is \303\251; the limit keeps its second byte only. \377 is never
	// UTF-8.
	commands := [][]string{{script(t, dir, "print", `printf '\303\251xyz\377end\n'`)}}
	h := newHarnessLimit(t, root, 9)
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if want := "\uFFFDxyz\uFFFDend\n"; got.Output != want || !got.Truncated {
		t.Errorf("the output = %q, truncated %t, want %q, truncated", got.Output, got.Truncated, want)
	}
}

// Once a run ends, what its commands still write is dropped: a process
// left running cannot change an ended run's output. It is still taken, so
// that such a process does not block on a full pipe.
func TestTailDropsWhatIsWrittenOnceSealed(t *testing.T) {
	out := &tail{limit: 64}
	if _, err := out.Write([]byte("kept\n")); err != nil {
		t.Fatal(err)
	}
	out.seal()
	if n, err := out.Write([]byte("late\n")); n != len("late\n") || err != nil {
		t.Errorf("Write after seal = %d, %v, want all of it taken", n, err)
	}
	out.line("$ late")
	if got, truncated := out.read(); got != "kept\n" || truncated {
		t.Errorf("the output = %q, truncated %t, want only what came before the seal", got, truncated)
	}
}
