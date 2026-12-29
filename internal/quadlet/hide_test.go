package quadlet

import (
	"strings"
	"testing"
)

// TestHideAndRestore hides the values of files and restores them: what is
// shown is as given, holds none of the values, and comes back byte for byte.
func TestHideAndRestore(t *testing.T) {
	for _, tc := range []struct{ name, file, shown string }{
		{"no variables", "[Container]\nImage=a/b:1\nExec=run --x=1\n", "[Container]\nImage=a/b:1\nExec=run --x=1\n"},
		{"one", "[Container]\nEnvironment=A=s3cret\n", "[Container]\nEnvironment=A=<hidden>\n"},
		{"several on a line", "[Container]\nEnvironment=A=s3cret  B=s3cret2\tC=\n", "[Container]\nEnvironment=A=<hidden>  B=<hidden>\tC=<hidden>\n"},
		{"quotes", "[Container]\nEnvironment=\"A=s3cret \\\"x\\\" 'y'\" B='s3cret 2' 'C=s3cret'\n", "[Container]\nEnvironment=A=<hidden> B=<hidden> C=<hidden>\n"},
		{"escapes", "[Container]\nEnvironment=A=s3cret\\x20\\s\\\\ B=\\141s3cret\n", "[Container]\nEnvironment=A=<hidden> B=<hidden>\n"},
		{"beyond ASCII", "[Container]\nEnvironment=A=s3crét→ B=\u00a0C=s3cret\n", "[Container]\nEnvironment=A=<hidden> B=<hidden>\n"},
		{"continued without a space", "[Container]\nEnvironment=A=x\\\n  s3cret=y\n# Environment=A=x\\\n#s3cret=y\n", "[Container]\nEnvironment=A=<hidden>\n# Environment=A=<hidden>\n"},
		{"continued between", "[Container]\nEnvironment=A=s3cret \\\n  B=s3cret2 \\\n# note\n  C=s3cret3\nImage=a/b:1\n", "[Container]\nEnvironment=A=<hidden> \\\n  B=<hidden> \\\n# <hidden>\n  C=<hidden>\nImage=a/b:1\n"},
		{"a comment between", "[Container]\nEnvironment=A=s3cret \\\n# B=s3cret \\\n#\n  ; it was s3cret \\\n C=s3cret\n", "[Container]\nEnvironment=A=<hidden> \\\n# B=<hidden>\n  ; <hidden>\n C=<hidden>\n"},
		{"continued within", "[Container]\nEnvironment=\"A=s3cret \\\n # note\n  more s3cret\" B=s3cret\n", "[Container]\nEnvironment=A=<hidden> B=<hidden>\n"},
		{"continued at once", "[Container]\nEnvironment= \\\n  A=s3cret\n", "[Container]\nEnvironment= \\\n  A=<hidden>\n"},
		{"repeated and empty lines", "[Container]\nEnvironment=A=s3cret\nEnvironment=\nEnvironment=B=s3cret\n", "[Container]\nEnvironment=A=<hidden>\nEnvironment=\nEnvironment=B=<hidden>\n"},
		{"set twice", "[Container]\nEnvironment=A=s3cret A=s3cret2\nEnvironment=\"A=s3cret 3\"\n", "[Container]\nEnvironment=A=<hidden> A=<hidden>\nEnvironment=A=<hidden>\n"},
		{"comments", "# top\n[Container]\n; Environment=A=s3cret1\nEnvironment=A=s3cret\n", "# top\n[Container]\n; Environment=A=<hidden>\nEnvironment=A=<hidden>\n"},
		{"comments' marks and spaces", "#Environment=A=s3cret\n  ## ;\t# Environment = \"A=s3cret 2\" B=s3cret  \r\n", "#Environment=A=<hidden>\n  ## ;\t# Environment = A=<hidden> B=<hidden>  \r\n"},
		{"comments that can't be read", "# Environment=\"A=s3cret\n# Environment=s3cret\n# Environment=\"A=s3cret 2\n", "# Environment=<hidden>\n# Environment=<hidden>\n# Environment=<hidden>\n"},
		{"comments with nothing to hide", "# Environment=\n# Environment\n# see Environment= below\n# PATH=x\n", "# Environment=\n# Environment\n# see Environment= below\n# PATH=x\n"},
		{"a comment continued", "[Container]\n# Environment=A=s3cret \\\n#   \"B=s3cret \\\r\n ;  more s3cret\"\n# note\nImage=a/b:1\n", "[Container]\n# Environment=A=<hidden> B=<hidden>\n# note\nImage=a/b:1\n"},
		{"a comment continued onto nothing", "[Container]\n# Environment=A=s3cret \\\nImage=a/b:1\n# Environment=A=s3cret2 \\\n\n# note\n# Environment=A=s3cret3 \\", "[Container]\n# Environment=A=<hidden>\nImage=a/b:1\n# Environment=A=<hidden>\n\n# note\n# Environment=A=<hidden>"},
		{"comments in continuations", "[Container]\nExec=run \\\n # Environment=A=s3cret \\\n # B=s3cret\n  now\nEnvironment=A=s3cret \\\n # Environment=B=s3cret\n # B=s3cret2 \\\n # \"C=s3cret\n # note\n # \"D=s3cret\n  E=s3cret\n", "[Container]\nExec=run \\\n # Environment=A=<hidden> B=<hidden>\n  now\nEnvironment=A=<hidden> \\\n # Environment=B=<hidden>\n # <hidden>\n # <hidden>\n # <hidden>\n  E=<hidden>\n"},
		{"a comment first, after a BOM", "\xEF\xBB\xBF# Environment=A=s3cret\n", "\xEF\xBB\xBF# Environment=A=<hidden>\n"},
		{"the mark itself in comments", "# Environment=<hidden>\n# <hidden>\n# Environment=A=<hidden>\n", "# Environment=<hidden>\n# <hidden>\n# Environment=A=<hidden>\n"},
		{"CRLF, a BOM, space around, and no last line end", "\xEF\xBB\xBF[Container]\r\n Environment = A=s3cret \r\nEnvironment=B=s3cret", "\xEF\xBB\xBF[Container]\r\n Environment = A=<hidden> \r\nEnvironment=B=<hidden>"},
		{"two sections", "[Service]\nEnvironment=A=s3cret\n[Container]\nEnvironment=A=s3cret2\n", "[Service]\nEnvironment=A=<hidden>\n[Container]\nEnvironment=A=<hidden>\n"},
		{"the mark itself", "[Container]\nEnvironment=\"A=<hidden>\" B=x<hidden>\nExec=echo <hidden>\n", "[Container]\nEnvironment=A=<hidden> B=<hidden>\nExec=echo <hidden>\n"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shown, err := HideEnvironment([]byte(tc.file))
			if err != nil || string(shown) != tc.shown {
				t.Fatalf("HideEnvironment = %q, %v; want %q", shown, err, tc.shown)
			}
			if strings.Contains(string(shown), "s3cr") {
				t.Errorf("a value is shown: %q", shown)
			}
			back, err := RestoreEnvironment(shown, []byte(tc.file))
			if err != nil || string(back) != tc.file {
				t.Errorf("RestoreEnvironment = %q, %v; want %q", back, err, tc.file)
			}
		})
	}
}

// TestRestoreChanged restores the values of files that were changed since
// they were shown.
func TestRestoreChanged(t *testing.T) {
	const stored = "[Container]\nImage=a/b:1\nEnvironment=\"A=s3cret 1\" B=s3cret2\nEnvironment=C=s3cret3\n"
	const commented = "[Container]\nEnvironment=A=s3cret\n# Environment=\"A=old s3cret\""
	const twice = "[Container]\nEnvironment=A=s3cret1\nEnvironment=A=s3cret2\n"
	for _, tc := range []struct{ name, stored, file, want string }{
		{"a variable changed", stored, "[Container]\nEnvironment=A=<hidden> B=new\n", "[Container]\nEnvironment=\"A=s3cret 1\" B=new\n"},
		{"moved, and quoted", stored, "[Container]\nEnvironment=C=<hidden>\nEnvironment=D=d \"A=<hidden>\"\n", "[Container]\nEnvironment=C=s3cret3\nEnvironment=D=d \"A=s3cret 1\"\n"},
		{"the first of two changed", twice, "[Container]\nEnvironment=A=new\nEnvironment=A=<hidden>\n", "[Container]\nEnvironment=A=new\nEnvironment=A=s3cret2\n"},
		{"one of two equal ones", "[Container]\nEnvironment=A=x A=x\n", "[Container]\nEnvironment=A=<hidden>\n", "[Container]\nEnvironment=A=x\n"},
		{"what is wrong otherwise is Check's", stored, "[Container]\nnonsense\nEnvironment=NOEQUALS\nEnvironment=C=<hidden>\n", "[Container]\nnonsense\nEnvironment=NOEQUALS\nEnvironment=C=s3cret3\n"},
		{"a new file", "", "[Container]\n# Environment=A=0\nEnvironment=A=1\n", "[Container]\n# Environment=A=0\nEnvironment=A=1\n"},
		{"a comment deleted", commented, "[Container]\nEnvironment=A=<hidden>\n", "[Container]\nEnvironment=A=s3cret\n"},
		{"a comment moved up from the end", commented, "[Container]\n  # Environment=A=<hidden>\nImage=a/b:1\nEnvironment=A=<hidden>\n", "[Container]\n  # Environment=\"A=old s3cret\"\nImage=a/b:1\nEnvironment=A=s3cret\n"},
		{"a comment changed", commented, "[Container]\n# Environment=A=new\n", "[Container]\n# Environment=A=new\n"},
		{"the line and its comment swapped", commented, "[Container]\n# Environment=A=<hidden>\nEnvironment=A=<hidden>\n", "[Container]\n# Environment=\"A=old s3cret\"\nEnvironment=A=s3cret\n"},
		{"a comment uncommented beside the line", commented, "[Container]\nEnvironment=A=<hidden>\nEnvironment=A=<hidden>\n", "[Container]\nEnvironment=A=s3cret\nEnvironment=A=s3cret\n"},
		{"one of two comments alike", "# Environment=A=x\n# Environment=A=x\n", "# Environment=A=<hidden>\n", "# Environment=A=x\n"},
		{"beside a comment written anew", "# Environment=A=x\n", "# Environment=A=new\n# Environment=A=<hidden>\n", "# Environment=A=new\n# Environment=A=x\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RestoreEnvironment([]byte(tc.file), []byte(tc.stored))
			if err != nil || string(got) != tc.want {
				t.Errorf("RestoreEnvironment = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestRestoreRefuses gives RestoreEnvironment files whose <hidden> stands
// for nothing: each error names the place, and shows no value.
func TestRestoreRefuses(t *testing.T) {
	const stored = "[Container]\nEnvironment=A=s3cret1 A=s3cret2 B=s3cret3\nSecret=pw,type=env,target=P\n"
	const commented = "[Container]\nEnvironment=A=s3cret1\n# Environment=C=s3cret2\n# Environment=C=s3cret3\n"
	for _, tc := range []struct{ name, stored, file, want string }{
		{"unknown", stored, "[Container]\nEnvironment=X=<hidden>\n", "line 2: X=<hidden> stands for a stored value, and the stored file sets no X in [Container]: keep the name it is stored under, or have a person set X, or a secret for it"},
		{"a secret's variable", stored, "[Container]\nEnvironment=P=<hidden>\n", "sets no P in"},
		{"another section", stored, "[Service]\nEnvironment=B=<hidden>\n", "sets no B in [Service]"},
		{"a new file", "", "[Container]\nEnvironment=A=<hidden>\n", "sets no A in"},
		{"one of two different ones", stored, "[Container]\nEnvironment=A=<hidden>\n", "the stored file sets A 2 times, not 1"},
		{"part of a value", stored, "[Container]\nEnvironment=B=x<hidden>\n", "line 2: B: <hidden> may only be a variable's whole value"},
		{"another key", stored, "[Container]\nExec=run <hidden>\n", "line 2: <hidden> may only be the whole value"},
		{"a comment", stored, "[Container]\n# <hidden>\n", "line 2: <hidden> may only be"},
		{"a comment in a continuation", stored, "[Container]\nEnvironment=B=<hidden> \\\n# <hidden>\n C=1\n", "line 3: the comment stands for a stored one"},
		{"no key", stored, "[Container]\n<hidden>\n", "line 2: not a Key=Value line"},
		{"a comment in a value", stored, "[Container]\nEnvironment=\"B=x \\\n# <hidden>\n y\"\n", "line 2: B: <hidden> may only be a variable's whole value"},
		{"a comment uncommented", commented, "[Container]\nEnvironment=C=<hidden>\n", "sets no C in [Container]"},
		{"a line commented out", commented, "[Container]\n# Environment=A=<hidden>\n", "line 2: the comment stands for a stored one, and [Container] of the stored file has none"},
		{"a comment in another section", commented, "[Service]\n\n# Environment=C=<hidden>\n", "line 3: the comment stands for a stored one, and [Service] of the stored file has none"},
		{"a comment changed in part", commented, "[Container]\n# Environment=C=<hidden> D=x\n", "has none that is shown so"},
		{"a comment more", commented, "[Container]\n# Environment=C=<hidden>\n# Environment=C=<hidden>\n# Environment=C=<hidden>\n", "has 2 that are shown so, not 3"},
		{"one of two different comments", commented, "[Container]\n# Environment=C=<hidden>\n", "has 2 that are shown so, not 1: keep as many, or delete them all"},
		{"a comment in a new file", "", "[Container]\n# Environment=<hidden>\n", "has none that is shown so"},
		{"an open quote", stored, "[Container]\nEnvironment=\"B=<hidden>\n", "line 2: Environment=: a \" quote is never closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RestoreEnvironment([]byte(tc.file), []byte(tc.stored))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RestoreEnvironment = %q, %v; want an error with %q", got, err, tc.want)
			}
			if strings.Contains(err.Error(), "s3cret") || strings.Count(err.Error(), "; line ") >= strings.Count(tc.file, Hidden) {
				t.Errorf("the error shows a value, or says it twice: %v", err)
			}
		})
	}
}

// TestProblemsShowNoValue breaks Environment= lines in each way a problem
// can be about: what is said of them never repeats a value, or a part of
// one that a missing quote or backslash made a word or a line of its own.
func TestProblemsShowNoValue(t *testing.T) {
	const image = "[Container]\nImage=docker.io/library/app1:1\n"
	for _, lines := range []string{
		"Environment=A=my s3cret\n",
		"Environment=A=my s3-cret=x\n",
		"Environment=\"A=s3cret\n",
		"Environment=\"A=my\ns3cret\"\n",
		"Environment=\"A=my\n[s3cret\"\n",
		"Environment=A=s3cret\\qs3cret\n",
		"Environment=A=s3cret\\n\n",
		"[Service]\nEnvironment=A=s3cret\n",
		"[Other]\nEnvironment=A=s3cret\n",
		"Environment\u00a0=A=s3cret\n",
		"Secret=pw,type=env,target=A\nEnvironment=A=s3cret\n",
	} {
		file := []byte(image + lines)
		_, checkErr := Check("app1", file)
		_, leftOut, leaveErr := LeaveOut(file)
		_, hideErr := HideEnvironment(file)
		var said []string
		for _, err := range []error{checkErr, Allow(file), leftOut, leaveErr, hideErr} {
			if err != nil {
				said = append(said, err.Error())
			}
		}
		if all := strings.Join(said, "\n"); strings.Contains(all, "s3") {
			t.Errorf("%q: a problem shows a value:\n%s", lines, all)
		} else if strings.Trim(all, "\n") == "" {
			t.Errorf("%q: no problem is said", lines)
		}
	}
}

// FuzzHideAndRestore checks that any file that can be hidden comes back byte
// for byte, and that hiding leaves nothing that hiding again would hide.
func FuzzHideAndRestore(f *testing.F) {
	f.Add("[Container]\nEnvironment=\"A=1 \\\n # c\n 2\" A='x'\\x20 \\\n B=\n")
	f.Add("# Environment=A=1 \\\n#B=2\n[Container]\nEnvironment=A=1 \\\n# B=2 \\\n;\"C=3\n D=4\n;; Environment = \"x\n")
	f.Fuzz(func(t *testing.T, file string) {
		shown, err := HideEnvironment([]byte(file))
		if err != nil {
			t.Skip()
		}
		back, err := RestoreEnvironment(shown, []byte(file))
		if err != nil || string(back) != file {
			t.Errorf("%q, shown as %q, came back as %q, %v", file, shown, back, err)
		}
		if again, err := HideEnvironment(shown); err != nil || string(again) != string(shown) {
			t.Errorf("%q, shown as %q, hides more once hidden again: %q, %v", file, shown, again, err)
		}
	})
}
