package quadlet

import (
	"slices"
	"testing"
)

// TestReadsLinesAsQuadlet reads files whose spaces and backslashes systemd's
// manual and Podman's Quadlet read differently, or that a reader of Unicode's
// spaces would: what counts is what Quadlet makes of them
// (pkg/systemd/parser of Podman 5.4.2).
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
