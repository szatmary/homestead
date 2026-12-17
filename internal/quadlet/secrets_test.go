package quadlet

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// A Secret= line names a secret whose value goes in a variable: Podman's
// syntax, with type=env and target= in either order after the name.
func TestSecretLines(t *testing.T) {
	file := containerWith(
		"Secret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN",
		"Secret=x,target=VAR,type=env",
	)
	def, err := Check("mediaserver", file)
	if err != nil {
		t.Fatal(err)
	}
	want := []SecretUse{{Name: "mediaserver/CLAIM_TOKEN", Target: "CLAIM_TOKEN"}, {Name: "x", Target: "VAR"}}
	if !reflect.DeepEqual(def.Secrets, want) {
		t.Errorf("Secrets = %+v, want %+v", def.Secrets, want)
	}
	wantAllowed(t, "Secret= lines", file, dataDir)
}

// Homestead takes only a secret as a variable, and only one a caller may
// name; any other Secret= is refused with the reason, Podman's default, a
// file, among them.
func TestSecretRefusals(t *testing.T) {
	for line, reason := range map[string]string{
		"Secret=foo":                            "Secret= takes only type=env",
		"Secret=foo,target=X":                   "Secret= takes only type=env",
		"Secret=foo,type=mount,target=/run/x":   "Secret= takes only type=env",
		"Secret=foo,type=env":                   "Secret= needs target=",
		"Secret=foo,type=env,target=1X":         `"1X" is not a variable`,
		"Secret=foo,type=env,target=X,uid=0":    "Secret= takes only type=env and target=, not uid=",
		"Secret=foo,type=env,type=env,target=X": "type= twice",
		"Secret=system/ca,type=env,target=X":    "the cluster's own",
		"Secret=a b,type=env,target=X":          `the secret's name "a b" holds ' '`,
		"Secret=-x,type=env,target=X":           `the secret's name "-x" starts with "-"`,
		"Secret=,type=env,target=X":             "may not be empty",
	} {
		problemAt(t, containerWith(line), 3, reason)
	}
	// A value written into the line by mistake is not repeated in the
	// problem: the option is named by its key.
	for _, line := range []string{
		"Secret=foo,type=env,target=X,value=zebra-quartz-7731",
		"Secret=foo,type=env,target=X,zebra-quartz-7731",
	} {
		_, err := Check("x", containerWith(line))
		if err == nil || strings.Contains(err.Error(), "zebra-quartz-7731") {
			t.Errorf("Check(%q) = %v; want a problem that does not repeat the value", line, err)
		}
	}
}

// A variable is set once: by one Secret= line, or by Environment=.
func TestSecretTargetSetTwice(t *testing.T) {
	problemAt(t, containerWith(
		"Secret=a,type=env,target=CLAIM_TOKEN",
		"Secret=b,type=env,target=CLAIM_TOKEN",
	), 4, "CLAIM_TOKEN is set twice")
	problemAt(t, containerWith(
		"Environment=TZ=UTC CLAIM_TOKEN=x",
		"Secret=a,type=env,target=CLAIM_TOKEN",
	), 4, "CLAIM_TOKEN is set twice")
	problemAt(t, containerWith(
		"Secret=a,type=env,target=CLAIM_TOKEN",
		"Environment=CLAIM_TOKEN=x",
	), 4, "CLAIM_TOKEN is set twice")
	// Environment= may set a variable twice, as systemd allows.
	if _, err := Check("x", containerWith("Environment=A=1", "Environment=A=2")); err != nil {
		t.Errorf("Check of a variable set twice by Environment= = %v, want nil", err)
	}
}

// Check reads every Environment= value, as the form does: a file whose
// variables the form can't read is refused, not stored to fail later.
func TestCheckReadsEnvironment(t *testing.T) {
	problemAt(t, containerWith(`Environment="A=1`), 3, "quote is never closed")
	problemAt(t, containerWith("Environment=NOEQUALS"), 3, "KEY=VALUE")
}

// A pasted Podman file whose Secret= is a file, Podman's default, is
// refused with the reason, not taken out or read as a variable.
func TestLeaveOutRefusesASecretFile(t *testing.T) {
	_, _, err := LeaveOut(containerWith("Secret=foo"), dataDir)
	problems, ok := errors.AsType[Problems](err)
	if !ok || len(problems) != 1 || problems[0].Line != 3 || !strings.Contains(problems[0].Message, "Secret= takes only type=env") {
		t.Errorf("LeaveOut of Secret=foo = %v, want the problem at line 3: Secret= takes only type=env", err)
	}
}

// The form reads a Secret= line as a variable that takes its value from
// the secret, with no value: the rows keep the file's order.
func TestFieldsFromFileReadsSecretRows(t *testing.T) {
	f, settings, err := FieldsFromFile([]byte(hs + "[Container]\nImage=r.io/x\nEnvironment=TZ=UTC\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\nEnvironment=A=1 B=2\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvVar{{Key: "TZ", Value: "UTC"}, {Key: "CLAIM_TOKEN", Secret: "mediaserver/CLAIM_TOKEN"}, {Key: "A", Value: "1"}, {Key: "B", Value: "2"}}
	if !reflect.DeepEqual(f.Environment, want) {
		t.Errorf("environment = %+v, want %+v", f.Environment, want)
	}
	if settings != nil {
		t.Errorf("settings = %+v, want none: a Secret= line is a row", settings)
	}
}

// A secret row is written as a Secret= line, and a file edited keeps every
// line the change does not touch, Secret= lines as written included.
func TestFileFromFieldsWritesSecretRows(t *testing.T) {
	f := Fields{Image: "r.io/x", AllNodes: true, Environment: []EnvVar{{Key: "TZ", Value: "UTC"}, {Key: "CLAIM_TOKEN", Secret: "mediaserver/CLAIM_TOKEN"}}}
	file := newFileOf(t, f)
	want := hs + "\n[Container]\nImage=r.io/x\nEnvironment=TZ=UTC\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\n"
	if string(file) != want {
		t.Errorf("new file = %q, want %q", file, want)
	}

	current := []byte(hs + "[Container]\nImage=r.io/x\n# the claim\nSecret=x,target=VAR,type=env\nEnvironment=A=1 B=2\n")
	for _, tc := range []struct {
		name string
		env  []EnvVar
		want string
	}{
		{"unchanged", []EnvVar{{Key: "VAR", Secret: "x"}, {Key: "A", Value: "1"}, {Key: "B", Value: "2"}},
			"Secret=x,target=VAR,type=env\nEnvironment=A=1 B=2\n"},
		{"another secret", []EnvVar{{Key: "VAR", Secret: "y"}, {Key: "A", Value: "1"}, {Key: "B", Value: "2"}},
			"Secret=y,type=env,target=VAR\nEnvironment=A=1 B=2\n"},
		{"a secret no more", []EnvVar{{Key: "VAR", Value: "plain"}, {Key: "A", Value: "1"}, {Key: "B", Value: "2"}},
			"Environment=VAR=plain\nEnvironment=A=1 B=2\n"},
		{"a variable made secret", []EnvVar{{Key: "VAR", Secret: "x"}, {Key: "A", Secret: "a"}, {Key: "B", Value: "2"}},
			"Secret=x,target=VAR,type=env\nSecret=a,type=env,target=A\nEnvironment=B=2\n"},
		{"the middle of a line made secret", []EnvVar{{Key: "VAR", Secret: "x"}, {Key: "A", Value: "1"}, {Key: "B", Secret: "b"}, {Key: "C", Value: "3"}},
			"Secret=x,target=VAR,type=env\nEnvironment=A=1\nSecret=b,type=env,target=B\nEnvironment=C=3\n"},
		{"a secret added", []EnvVar{{Key: "VAR", Secret: "x"}, {Key: "A", Value: "1"}, {Key: "B", Value: "2"}, {Key: "C", Secret: "c"}},
			"Secret=x,target=VAR,type=env\nEnvironment=A=1 B=2\nSecret=c,type=env,target=C\n"},
		{"a secret dropped", []EnvVar{{Key: "A", Value: "1"}, {Key: "B", Value: "2"}},
			"Environment=A=1 B=2\n"},
	} {
		f := Fields{Image: "r.io/x", AllNodes: true, Environment: tc.env}
		got, err := FileFromFields(f, current)
		if err != nil {
			t.Errorf("%s: FileFromFields = %v", tc.name, err)
			continue
		}
		if want := hs + "[Container]\nImage=r.io/x\n# the claim\n" + tc.want; string(got) != want {
			t.Errorf("%s: FileFromFields = %q, want %q", tc.name, got, want)
		}
		if back, _, err := FieldsFromFile(got); err != nil || !reflect.DeepEqual(back.Environment, tc.env) {
			t.Errorf("%s: read back, the rows are %+v, %v; want %+v", tc.name, back.Environment, err, tc.env)
		}
	}
}

// A secret row carries no value: the value goes beside the file, in
// secret_values, and no problem shows it. Its name and variable follow the
// rules a Secret= line does.
func TestSecretRowRefusals(t *testing.T) {
	const value = "hunter2-distinctive"
	for _, tc := range []struct {
		name string
		env  []EnvVar
		want string
	}{
		{"a value", []EnvVar{{Key: "CLAIM_TOKEN", Value: value, Secret: "mediaserver/CLAIM_TOKEN"}}, "a secret's value goes in secret_values"},
		{"a system secret", []EnvVar{{Key: "X", Secret: "system/ca"}}, "the cluster's own"},
		{"a bad name", []EnvVar{{Key: "X", Secret: "a b"}}, `the secret's name "a b"`},
		{"a bad variable", []EnvVar{{Key: "1X", Secret: "x"}}, "1X"},
		{"a variable set twice", []EnvVar{{Key: "X", Value: "1"}, {Key: "X", Secret: "x"}}, "X is set twice"},
	} {
		for _, current := range [][]byte{nil, []byte(hs + "[Container]\nImage=r.io/y\n")} {
			got, err := FileFromFields(Fields{Image: "r.io/x", AllNodes: true, Environment: tc.env}, current)
			if _, ok := errors.AsType[Problems](err); !ok || !strings.Contains(err.Error(), tc.want) || got != nil {
				t.Errorf("%s: FileFromFields = %q, %v; want Problems saying %q", tc.name, got, err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), value) {
				t.Errorf("%s: the problem %q shows the value", tc.name, err)
			}
		}
	}
}

// RenameSecrets changes the name of each Secret= line, and no other byte;
// Quadlet keeps the lines as written.
func TestRenameSecrets(t *testing.T) {
	file := []byte(hs + "[Container]\r\nImage=r.io/x\r\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\r\n# Secret=not,type=env,target=A\r\nEnvironment=B=Secret=c\r\nSecret=x,target=VAR,type=env")
	got := RenameSecrets(file, func(name string) string { return "homestead-" + strings.ReplaceAll(name, "/", "-") })
	want := hs + "[Container]\r\nImage=r.io/x\r\nSecret=homestead-mediaserver-CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\r\n# Secret=not,type=env,target=A\r\nEnvironment=B=Secret=c\r\nSecret=homestead-x,target=VAR,type=env"
	if string(got) != want {
		t.Errorf("RenameSecrets = %q, want %q", got, want)
	}
	if q := Quadlet(file); !bytes.Contains(q, []byte("Secret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\r\n")) || !bytes.HasSuffix(q, []byte("Secret=x,target=VAR,type=env")) {
		t.Errorf("Quadlet = %q, want the Secret= lines as written", q)
	}
}

// NamesSecret says whether a file's [Container] section has a Secret= line,
// whatever it names: one in another section, in a comment, or in a value is
// none. A file that is not a unit file is an error.
func TestNamesSecret(t *testing.T) {
	for file, want := range map[string]bool{
		"[Container]\nImage=x\nSecret=homestead-0123abcd,type=env,target=A\n": true,
		"[Container]\nImage=x\n# Secret=a,type=env,target=A\n":                false,
		"[Unit]\nSecret=a\n[Container]\nImage=x\n":                            false,
		"[Container]\nImage=x\nEnvironment=B=Secret=a\n":                      false,
	} {
		if got, err := NamesSecret([]byte(file)); err != nil || got != want {
			t.Errorf("NamesSecret(%q) = %v, %v; want %v", file, got, err, want)
		}
	}
	if _, err := NamesSecret([]byte("[Container\nImage=x\n")); err == nil {
		t.Error("NamesSecret of a file that is not a unit file = nil error, want one")
	}
}
