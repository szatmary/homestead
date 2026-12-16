package quadlet

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/szatmary/homestead/internal/secretname"
)

// SecretUse is a secret a container names, with a Secret= line of its
// [Container] section, in Podman's syntax: the container gets the secret's
// value in the environment variable Target.
type SecretUse struct {
	Name, Target string
}

// secretKey is the key of a Secret= line, and the options of one that
// Homestead takes: a secret only as a variable.
const (
	secretKey     = "Secret"
	secretTypeEnv = "env"
)

// parseSecret returns the secret that value, the value of a Secret= line,
// names, or why it names none: Homestead takes only a secret it may name
// (secretNameProblem), as a variable, with exactly the options type=env and
// target=<variable>, in either order. Podman's default type is a file, so a
// line without type=env is refused, not read as a variable.
func parseSecret(value string) (SecretUse, string) {
	name, options, _ := strings.Cut(value, ",")
	if problem := secretNameProblem(name); problem != "" {
		return SecretUse{}, problem
	}
	typeOnly := fmt.Sprintf("Secret= takes only type=env: write Secret=%s,type=env,target=<variable>", name)
	var typ, target string
	sawType, sawTarget := false, false
	for _, option := range optionsOf(options) {
		key, v, hasValue := strings.Cut(option, "=")
		switch {
		case key == "type" && sawType, key == "target" && sawTarget:
			return SecretUse{}, fmt.Sprintf("Secret= has %s= twice", key)
		case key == "type":
			typ, sawType = v, true
		case key == "target":
			target, sawTarget = v, true
		case hasValue:
			// An option is named by its key, and a word without "=" not at
			// all: a value written in the line by mistake is not repeated.
			return SecretUse{}, fmt.Sprintf("Secret= takes only type=env and target=, not %s=", key)
		default:
			return SecretUse{}, "Secret= takes only type=env and target="
		}
	}
	switch {
	case typ != secretTypeEnv:
		return SecretUse{}, typeOnly
	case !sawTarget:
		return SecretUse{}, fmt.Sprintf("Secret= needs target=, the variable to set: write Secret=%s,type=env,target=<variable>", name)
	case !validEnvKey(target):
		return SecretUse{}, fmt.Sprintf("Secret= target %q is not a variable: letters, digits and _, not starting with a digit", target)
	}
	return SecretUse{Name: name, Target: target}, ""
}

// optionsOf returns the options of a Secret= line, written after its name
// and separated by commas: none if nothing follows the name.
func optionsOf(options string) []string {
	if options == "" {
		return nil
	}
	return strings.Split(options, ",")
}

// secretNameProblem returns why a container may not name the secret name,
// or "": the name breaks the rule of secret names, or it is one of the
// cluster's own, under secretname.SystemPrefix.
func secretNameProblem(name string) string {
	if err := secretname.Check(name); err != nil {
		return "Secret=: " + err.Error()
	}
	if strings.HasPrefix(name, secretname.SystemPrefix) {
		return fmt.Sprintf("Secret= may not name %s: the secrets under %s are the cluster's own", name, secretname.SystemPrefix)
	}
	return ""
}

// secretLine is the Secret= line that sets the variable of v, a secret row,
// from its secret.
func secretLine(v EnvVar) string {
	return secretKey + "=" + v.Secret + ",type=" + secretTypeEnv + ",target=" + v.Key
}

// setTwice returns the index in vars of the second setting of each variable
// that a secret of vars sets and another of vars sets too, in order. A
// variable that only Environment= sets may be set again, as systemd allows:
// the last one counts.
func setTwice(vars []EnvVar) []int {
	type setting struct {
		count, second int
		secret        bool
	}
	byKey := map[string]*setting{}
	var twice []int
	for i, v := range vars {
		s := byKey[v.Key]
		if s == nil {
			s = &setting{}
			byKey[v.Key] = s
		}
		s.count++
		if s.count == 2 {
			s.second = i
		}
		s.secret = s.secret || v.Secret != ""
	}
	for _, s := range byKey {
		if s.count > 1 && s.secret {
			twice = append(twice, s.second)
		}
	}
	slices.Sort(twice)
	return twice
}

// NamesSecret says whether file names a secret, with a Secret= line in its
// [Container] section, whatever the line says. It is an error, the
// Problems, if file is not a unit file.
func NamesSecret(file []byte) (bool, error) {
	return hasAssignment(file, containerSection, secretKey, func(string) bool { return true })
}

// RenameSecrets returns file with the name in each Secret= line of its
// [Container] section replaced by rename(name), as a node gives Podman the
// names it keeps the secrets under. Every other byte stays, and so does the
// rest of each Secret= line. file must pass Check: one that does not parse
// is a bug, and RenameSecrets panics.
func RenameSecrets(file []byte, rename func(name string) string) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.RenameSecrets: file does not pass Check: " + problems.Error()))
	}
	e := newEditor(lines)
	for i, l := range lines {
		if l.kind == kindAssignment && l.section == containerSection && l.key == secretKey {
			name, _, _ := strings.Cut(l.value, ",")
			e.replace[i] = secretKey + "=" + rename(name) + l.value[len(name):]
		}
	}
	return e.assemble(len(lines) == 0 || lines[len(lines)-1].eol != nil)
}
