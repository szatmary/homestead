package quadlet

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// A Secret= line names a secret whose value goes in a variable, or in a
// read-only file: Podman's syntax, with type= and target= in any order after
// the name, and mode= for a file.
func TestSecretLines(t *testing.T) {
	file := containerWith(
		"Secret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN",
		"Secret=x,target=VAR,type=env",
		"Secret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0600",
	)
	def, err := Check("mediaserver", file)
	if err != nil {
		t.Fatal(err)
	}
	want := []SecretUse{
		{Name: "mediaserver/CLAIM_TOKEN", Type: SecretEnv, Target: "CLAIM_TOKEN"},
		{Name: "x", Type: SecretEnv, Target: "VAR"},
		{Name: "app1/etc/app/key", Type: SecretMount, Target: "/etc/app/key", Mode: 0o600},
	}
	if !reflect.DeepEqual(def.Secrets, want) {
		t.Errorf("Secrets = %+v, want %+v", def.Secrets, want)
	}
	wantAllowed(t, "Secret= lines", file, dataDir)
}

// Homestead takes a secret as a variable or a file, and only one a caller
// may name; any other Secret= is refused with the reason, Podman's default,
// a file at a path Homestead would choose, among them.
func TestSecretRefusals(t *testing.T) {
	for line, reason := range map[string]string{
		"Secret=foo":                            "Secret= needs a type: write type=env,target=<variable> or type=mount,target=<path>",
		"Secret=foo,target=X":                   "Secret= needs a type",
		"Secret=foo,type=env":                   "Secret= needs target=",
		"Secret=foo,type=env,target=1X":         "Secret= target= is not a variable",
		"Secret=foo,type=env,target=X,uid=0":    "a secret file belongs to the user the container runs as",
		"Secret=foo,type=env,target=X,size=1":   "Secret= takes only type=, target= and mode=, not size=",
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

// parseSecret reads a file's line: type=mount, a target= path, and mode=,
// in any order, with 0400 when the line gives no mode.
func TestParseSecretMount(t *testing.T) {
	for value, want := range map[string]SecretUse{
		"team/app,type=mount,target=/etc/app/key,mode=0400": {Name: "team/app", Type: SecretMount, Target: "/etc/app/key", Mode: 0o400},
		"team/app,mode=0600,target=/k,type=mount":           {Name: "team/app", Type: SecretMount, Target: "/k", Mode: 0o600},
		"team/app,type=mount,target=/run/secrets/token":     {Name: "team/app", Type: SecretMount, Target: "/run/secrets/token", Mode: 0o400},
		"team/app,type=mount,target=/k,mode=0":              {Name: "team/app", Type: SecretMount, Target: "/k", Mode: 0},
		"team/app,type=mount,target=/k,mode=640":            {Name: "team/app", Type: SecretMount, Target: "/k", Mode: 0o640},
		"team/app,type=mount,target=/a/b.c_d-e,mode=0777":   {Name: "team/app", Type: SecretMount, Target: "/a/b.c_d-e", Mode: 0o777},
	} {
		if got, problem := parseSecret(value); problem != "" || got != want {
			t.Errorf("parseSecret(%q) = %+v, %q; want %+v", value, got, problem, want)
		}
	}
}

// A variable's line reads as it did: no mode.
func TestParseSecretEnvUnchanged(t *testing.T) {
	want := SecretUse{Name: "team/app", Type: SecretEnv, Target: "TOKEN"}
	for _, value := range []string{"team/app,type=env,target=TOKEN", "team/app,target=TOKEN,type=env"} {
		if got, problem := parseSecret(value); problem != "" || got != want {
			t.Errorf("parseSecret(%q) = %+v, %q; want %+v", value, got, problem, want)
		}
	}
}

// A line parseSecret refuses gets the reason, which repeats nothing written
// after the secret's name but the options' names: a value pasted into the
// line by mistake is not shown.
func TestParseSecretMountProblems(t *testing.T) {
	const file = "team/app,type=mount,target=/etc/app/key"
	const forms = "type=env,target=<variable> or type=mount,target=<path>"
	for value, want := range map[string]string{
		"team/app":                                 forms,
		"team/app,target=/k":                       forms,
		"team/app,type=file,target=/k":             forms,
		"team/app,type=mount":                      "target=",
		"team/app,type=mount,target=etc/k":         "absolute",
		"team/app,type=mount,target=/etc/../k":     "clean",
		"team/app,type=mount,target=/etc//k":       "clean",
		"team/app,type=mount,target=/etc/k/":       "clean",
		"team/app,type=mount,target=/etc/./k":      "clean",
		"team/app,type=mount,target=/":             "absolute",
		"team/app,type=mount,target=":              "absolute",
		"team/app,type=mount,target=/etc/my key":   "letters, digits",
		"team/app,type=mount,target=/etc/a+b":      "letters, digits",
		"team/app,type=mount,target=/etc/a:b":      "letters, digits",
		file + ",mode=0800":                        "mode=",
		file + ",mode=01777":                       "mode=",
		file + ",mode=1777":                        "mode=",
		file + ",mode=rw":                          "mode=",
		file + ",mode=":                            "mode=",
		file + ",mode=-1":                          "mode=",
		file + ",uid=0":                            "a secret file belongs to the user the container runs as",
		file + ",gid=0":                            "a secret file belongs to the user the container runs as",
		"team/app,type=env,target=TOKEN,mode=0400": "only with type=mount",
		"team/app,type=mount,target=/k,size=1":     "size=",
		file + ",mode=0400,mode=0600":              "twice",
		file + ",target=/k":                        "twice",
		"team/app,type=mount,type=mount,target=/k": "twice",
	} {
		_, problem := parseSecret(value)
		if !strings.Contains(problem, want) {
			t.Errorf("parseSecret(%q) gives the problem %q, want one saying %q", value, problem, want)
		}
		name, options, _ := strings.Cut(value, ",")
		shown := strings.ReplaceAll(problem, name, "")
		for _, option := range optionsOf(options) {
			if _, v, _ := strings.Cut(option, "="); v != "" && v != string(SecretEnv) && v != string(SecretMount) && strings.Contains(shown, v) {
				t.Errorf("parseSecret(%q) gives the problem %q, which repeats %q", value, problem, v)
			}
		}
	}
	for _, value := range []string{
		"team/app,type=mount,target=/k,zebra-quartz-7731",
		"team/app,type=mount,target=/k,value=zebra-quartz-7731",
		"team/app,type=mount,target=/k,mode=zebra-quartz-7731",
		"team/app,type=mount,target=zebra-quartz-7731",
		"team/app,type=mount,target=/zebra quartz 7731",
		"team/app,type=zebra-quartz-7731,target=/k",
		"team/app,type=mount,target=/k,uid=zebra-quartz-7731",
		"team/app,type=mount,target=/k,zebraquartz=",
		"team/app,type=env,target=zebra-quartz-7731",
		"a,type=mount,target=/k,c2VjcmV0cGFzcw==", // padded base64 holds "="
	} {
		if _, problem := parseSecret(value); problem == "" || strings.Contains(problem, "zebra") || strings.Contains(problem, "c2Vj") {
			t.Errorf("parseSecret(%q) gives the problem %q; want one that does not repeat the value", value, problem)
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

// A pasted Podman file whose Secret= has no type, Podman's default of a
// file at a path Homestead would choose, is refused with the reason, not
// taken out or read as a variable.
func TestLeaveOutRefusesASecretWithNoType(t *testing.T) {
	_, _, err := LeaveOut(containerWith("Secret=foo"), dataDir)
	problems, ok := errors.AsType[Problems](err)
	if !ok || len(problems) != 1 || problems[0].Line != 3 || !strings.Contains(problems[0].Message, "Secret= needs a type") {
		t.Errorf("LeaveOut of Secret=foo = %v, want the problem at line 3: Secret= needs a type", err)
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

// A node writes each secret file itself, so Podman is given the container's
// file without the lines that name one, and every other byte of it.
func TestWithoutSecretFiles(t *testing.T) {
	const head = "[Container]\nImage=x\nSecret=team/token,type=env,target=TOKEN\n# the key\n"
	const mount = "Secret=team/key,type=mount,target=/etc/app/key,mode=0400\n"
	const tail = "Exec=run\n"
	if got := string(WithoutSecretFiles([]byte(head + mount + tail))); got != head+tail {
		t.Errorf("WithoutSecretFiles = %q, want %q", got, head+tail)
	}
}
