package quadlet

import (
	"slices"
	"testing"
)

// TestReadsLinesAsQuadlet reads files whose spaces and backslashes systemd's
// manual and the Quadlet of Podman 5.4.2 read differently, or that a reader of Unicode's
// spaces would: what counts is what that Quadlet makes of them
// (pkg/systemd/parser of Podman 5.4.2), but at the end of a file.
func TestReadsLinesAsQuadlet(t *testing.T) {
	const image = "[Container]\nImage=docker.io/library/app1:1\n"
	for _, tc := range []struct {
		name, lines string
		env         []EnvVar
		command     string
	}{
		{"a no-break space is part of a word", "Environment=A=x\u00a0y=z B=\u2003w\n", []EnvVar{{Key: "A", Value: "x\u00a0y=z"}, {Key: "B", Value: "\u2003w"}}, ""},
		{"and starts a value", "Exec=\u00a0run\n", nil, "\u00a0run"},
		{"a vertical tab is too, within a value", "Environment=\v A=x\vy B=z\n", []EnvVar{{Key: "A", Value: "x\vy"}, {Key: "B", Value: "z"}}, ""},
		{"a line is trimmed of every space", "\u2003Environment=A=x\u00a0\n", []EnvVar{{Key: "A", Value: "x"}}, ""},
		{"a continuation adds no space", "Environment=A=x\\\n  y=z \\\n  B=w\n", []EnvVar{{Key: "A", Value: "xy=z"}, {Key: "B", Value: "w"}}, ""},
		{"any backslash at the end continues", "Exec=run \\\\\nEnvironment=A=x\n", nil, `run \Environment=A=x`},
		{"past blank lines and comments", "Exec=run \\\n\n# note\n\n now\nEnvironment=A=x\n", []EnvVar{{Key: "A", Value: "x"}}, "run now"},
		{"the last line's does not", "Exec=run \\", nil, "run"},
		{"nor do several there", "Exec=run \\\\\n\\\n\n# note\n", nil, "run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, err := FieldsFromFile([]byte(image + tc.lines))
			if err != nil || !slices.Equal(f.Environment, tc.env) || f.Command != tc.command {
				t.Errorf("FieldsFromFile = %q, %q, %v; want %q, %q", f.Environment, f.Command, err, tc.env, tc.command)
			}
		})
	}
}

// TestQuotedWordsSurvive writes values with every kind of space into a file,
// and reads them back.
func TestQuotedWordsSurvive(t *testing.T) {
	for _, v := range []string{"x\u00a0", "\u2003x", "x y", "x\vy", "x\\", "\u0085"} {
		fields := Fields{Image: "docker.io/library/app1:1", Copies: 1, Environment: []EnvVar{{Key: "A", Value: v}}}
		file, err := FileFromFields(fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, _, err := FieldsFromFile(file); err != nil || !slices.Equal(got.Environment, fields.Environment) {
			t.Errorf("%q came back as %q, %v from %q", v, got.Environment, err, file)
		}
	}
}

// TestOneLineEach writes files as every version of Podman reads alike.
func TestOneLineEach(t *testing.T) {
	for _, tc := range []struct{ name, file, want string }{
		{"no continued line", "# a\\\n\n[S]\r\n A = 1 \n;b=c\nB=\\x\n[T] \nC=", "# a\\\n\n[S]\r\n A = 1 \n;b=c\nB=\\x\n[T] \nC="},
		{"continued lines", "[S]\nA = 1 \\\n\n# b\n  2\\\n3 \nB=4\n", "[S]\nA=1 23\nB=4\n"},
		{"each with its own line ending", "[S]\r\nA=1\\\r\n2\r\nB=4\\\n5", "[S]\r\nA=12\r\nB=45"},
		{"a continued key, header and blank line", "\\\n\\\n\n[S\\\n]\nA\\\nB=1\n\\\n# a\n", "[S]\nAB=1\n"},
		{"backslashes that continue nothing", "[S]\nA=1 \\ \\\\\n\\\n\n# b\n", "[S]\nA=1\n"},
		{"comments that Podman 4.9 continues", "[S]\n#A=1 \\\n  ;B=2\\ \nC=3\n", "[S]\nC=3\n"},
		{"spaces in a header", "[ S ]\nA=1\n", "[S]\nA=1\n"},
	} {
		if got := string(OneLineEach([]byte(tc.file))); got != tc.want {
			t.Errorf("%s: OneLineEach(%q) = %q, want %q", tc.name, tc.file, got, tc.want)
		}
	}
}

// TestEditsEndADanglingLine adds lines after one whose backslash continues
// it onto nothing: it takes in none of them, and keeps its comments.
func TestEditsEndADanglingLine(t *testing.T) {
	const image = "[Container]\nImage=docker.io/library/app1:1\n"
	const dangling = image + "Exec=run \\\n --now \\\\\n # note\n\\\n"
	const ended = image + "Exec=run \\\n --now\n # note\n\n"
	if got, want := string(WithLine([]byte(dangling), "Container", "UserNS", "auto")), ended+"UserNS=auto\n"; got != want {
		t.Errorf("WithLine = %q, want %q", got, want)
	}
	if got, want := string(WithKey([]byte(dangling), "Service", "Restart", "no")), ended+"\n[Service]\nRestart=no\n"; got != want {
		t.Errorf("WithKey = %q, want %q", got, want)
	}
	if got, want := string(WithDefault([]byte(image+"[Service]\\"), "Service", "Restart", "no")), image+"[Service]\nRestart=no\n"; got != want {
		t.Errorf("WithDefault = %q, want %q", got, want)
	}
	fields, _, err := FieldsFromFile([]byte(dangling))
	if err != nil {
		t.Fatal(err)
	}
	if same, err := FileFromFields(fields, []byte(dangling)); err != nil || string(same) != dangling {
		t.Errorf("FileFromFields, with nothing changed = %q, %v; want the file as it was", same, err)
	}
	fields.KeepLogs = true
	file, err := FileFromFields(fields, []byte(dangling))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := FieldsFromFile(file); err != nil || got.Command != "run --now" || !got.KeepLogs {
		t.Errorf("FileFromFields = %q, read as %+v, %v", file, got, err)
	}
}
