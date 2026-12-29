package quadlet

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/szatmary/homestead/internal/secretname"
)

// SecretType is how a container gets a secret's value: the type= option of
// its Secret= line.
type SecretType string

const (
	SecretEnv   SecretType = "env"   // the value in an environment variable
	SecretMount SecretType = "mount" // the value in a read-only file
)

// SecretUse is a secret a container names, with a Secret= line of its
// [Container] section, in Podman's syntax: the container gets the secret's
// value in the environment variable Target, or in a read-only file at
// Target, owned by the user the container runs as.
type SecretUse struct {
	Name   string
	Type   SecretType
	Target string // the variable (SecretEnv), or the file's path in the container (SecretMount)
	Mode   uint32 // a file's mode; 0400 when the line gives none; 0 for a variable
}

// SecretFile is a secret the container gets as a read-only file, owned by
// the user it runs as: a Secret=…,type=mount line, as the form shows it.
type SecretFile struct {
	Path   string // in the container
	Secret string // the secret's name
	Mode   uint32 // 0 to 0777
}

// secretKey is the key of a Secret= line.
const secretKey = "Secret"

const (
	// defaultSecretMode is a secret file's mode when its line gives none:
	// Homestead writes the file, so Podman's 0444 does not apply, and only
	// the user the container runs as reads it.
	defaultSecretMode = 0o400
	// maxSecretMode is the largest mode of a secret file: no setuid, setgid
	// or sticky bit.
	maxSecretMode = 0o777
)

// secretForms is how a Secret= line names its type and target, as a
// problem tells it.
const secretForms = "type=env,target=<variable> or type=mount,target=<path>"

// parseSecret returns the secret that value, the value of a Secret= line,
// names, or why it names none: Homestead takes only a secret it may name
// (secretNameProblem), with the options type= and target=, both required,
// and mode= with type=mount, in any order. type=env sets the variable
// target=; type=mount gives a read-only file at the path target=
// (secretPathProblem), with mode=, 1 to 4 octal digits up to 0777, or 0400.
// Podman's default type is a file at a path of Podman's, so a line without
// type= is refused, not read as either. uid= and gid= are refused: a file
// belongs to the user the container runs as. A problem repeats nothing
// written after the name but what looks like an option's name
// (looksLikeOption): a value pasted into the line by mistake is not shown.
func parseSecret(value string) (SecretUse, string) {
	name, options, _ := strings.Cut(value, ",")
	if problem := secretNameProblem(name); problem != "" {
		return SecretUse{}, problem
	}
	given := map[string]string{} // type=, target= and mode=, by key
	for _, option := range optionsOf(options) {
		key, v, _ := strings.Cut(option, "=")
		switch key {
		case "type", "target", "mode":
			if _, twice := given[key]; twice {
				return SecretUse{}, fmt.Sprintf("Secret= has %s= twice", key)
			}
			given[key] = v
		case "uid", "gid":
			return SecretUse{}, "Secret= takes no uid= or gid=: a secret file belongs to the user the container runs as"
		default:
			if looksLikeOption(option) {
				return SecretUse{}, fmt.Sprintf("Secret= takes only type=, target= and mode=, not %s=", key)
			}
			return SecretUse{}, "Secret= takes only type=, target= and mode="
		}
	}
	typ, sawType := given["type"]
	target, sawTarget := given["target"]
	mode, sawMode := given["mode"]
	switch {
	case !sawType:
		return SecretUse{}, "Secret= needs a type: write " + secretForms
	case SecretType(typ) == SecretEnv:
		return parseSecretEnv(name, target, sawTarget, sawMode)
	case SecretType(typ) == SecretMount:
		return parseSecretMount(name, target, sawTarget, mode, sawMode)
	}
	return SecretUse{}, "Secret= type= is env or mount: write " + secretForms
}

// maxOptionName is the most letters of an option's name that a problem
// repeats.
const maxOptionName = 8

// looksLikeOption says whether option, one parseSecret does not know, starts
// with what reads as an option's name: 1 to maxOptionName lowercase
// letters and a "=". Anything else may be a value pasted into the line by
// mistake, as a word without "=" may, or one in base64, whose padding is "=".
func looksLikeOption(option string) bool {
	key, _, hasValue := strings.Cut(option, "=")
	return hasValue && key != "" && len(key) <= maxOptionName &&
		!strings.ContainsFunc(key, func(c rune) bool { return c < 'a' || c > 'z' })
}

// parseSecretEnv returns the variable a Secret= line of type=env names,
// with target=, if it sawTarget, or why it names none, as parseSecret says.
func parseSecretEnv(name, target string, sawTarget, sawMode bool) (SecretUse, string) {
	switch {
	case sawMode:
		return SecretUse{}, "Secret= takes mode= only with type=mount"
	case !sawTarget:
		return SecretUse{}, fmt.Sprintf("Secret= needs target=, the variable to set: write Secret=%s,type=env,target=<variable>", name)
	case !validEnvKey(target):
		return SecretUse{}, "Secret= target= is not a variable: letters, digits and _, not starting with a digit"
	}
	return SecretUse{Name: name, Type: SecretEnv, Target: target}, ""
}

// parseSecretMount returns the file a Secret= line of type=mount names,
// with target=, if it sawTarget, and mode=, if it sawMode, or why it names
// none, as parseSecret says.
func parseSecretMount(name, target string, sawTarget bool, mode string, sawMode bool) (SecretUse, string) {
	if !sawTarget {
		return SecretUse{}, fmt.Sprintf("Secret= needs target=, the file's path in the container: write Secret=%s,type=mount,target=<path>", name)
	}
	if why := secretPathProblem(target); why != "" {
		return SecretUse{}, "Secret= target= " + why
	}
	use := SecretUse{Name: name, Type: SecretMount, Target: target, Mode: defaultSecretMode}
	if sawMode {
		m, err := strconv.ParseUint(mode, 8, 32)
		if len(mode) > 4 || err != nil || m > maxSecretMode {
			return SecretUse{}, "Secret= mode= is 1 to 4 octal digits, from 0000 to 0777"
		}
		use.Mode = uint32(m) // at most maxSecretMode
	}
	return use, ""
}

// secretPathProblem returns why p is no path for a secret file, or "": it
// is not absolute, or is /, or is not clean (no . or .. parts, no //, no /
// at its end), or holds a character a secret's name may not
// (secretname.IsNameChar), so that a path can be part of a name and can't
// break a Secret= line's commas. The reason does not repeat p: it follows
// what it is about, as in "Secret= target= " and a reason.
func secretPathProblem(p string) string {
	switch {
	case !path.IsAbs(p) || p == "/":
		return "is not an absolute path to a file"
	case path.Clean(p) != p:
		return "is not a clean path: no . or .. parts, no // and no / at the end"
	case strings.ContainsFunc(p, func(c rune) bool { return !secretname.IsNameChar(c) }):
		return "may hold only letters, digits, ., _, - and /"
	}
	return ""
}

// secretFileProblems returns a problem for each secret file of files, the
// paths where type=mount Secret= lines put files, in line order, that can't
// be bound where it is, once every line is read: at the path of a folder of
// folders or of what a line of mounts mounts, above either or above another
// secret file, inside a Network folder, or at the path of a secret file
// before it. A file can't be bound where a folder must be, and a NetworkFolder
// folder is a share other containers and machines use, which a read-only
// one can't take a mount point in. Inside a Local or Cluster folder, or
// inside what a line mounts, a file can go. Inside and above go by whole
// parts of a path. A problem does not repeat the path, as parseSecret's do
// not.
func secretFileProblems(files []mount, folders []folderLine, mounts []mount) Problems {
	var problems Problems
	for k, file := range files {
		if why := secretFilePlaceProblem(file.destination, files[:k], files[k+1:], folders, mounts); why != "" {
			problems = append(problems, Problem{file.line, why})
		}
	}
	return problems
}

// secretFilePlaceProblem returns why a secret file can't be bound at p, a
// clean path (secretPathProblem), as secretFileProblems says, or "": before
// and after are the other secret files, those before its line and those
// after.
func secretFilePlaceProblem(p string, before, after []mount, folders []folderLine, mounts []mount) string {
	for _, f := range folders {
		switch {
		case f.path == p:
			return fmt.Sprintf("Secret= target= is a folder's path: line %d's", f.line)
		case inside(f.path, p):
			return fmt.Sprintf("Secret= target= is above the folder of line %d", f.line)
		case f.network != nil && inside(p, f.path):
			return fmt.Sprintf("Secret= target= is inside a Network folder: line %d's", f.line)
		}
	}
	for _, m := range mounts {
		switch destination := path.Clean(m.destination); {
		case destination == p:
			return fmt.Sprintf("Secret= target= is mounted by line %d", m.line)
		case inside(destination, p):
			return fmt.Sprintf("Secret= target= is above what line %d mounts", m.line)
		}
	}
	for _, other := range before {
		if other.destination == p {
			return fmt.Sprintf("Secret= target= is set twice: line %d has it too", other.line)
		}
	}
	for _, other := range slices.Concat(before, after) {
		if inside(other.destination, p) {
			return fmt.Sprintf("Secret= target= is above the secret file of line %d", other.line)
		}
	}
	return ""
}

// inside says whether p is inside the folder dir, by whole parts: /data/x
// is inside /data, and /data2 is not. Both are clean paths, and dir is not
// /, as no folder's or secret file's path is.
func inside(p, dir string) bool {
	return strings.HasPrefix(p, dir+"/")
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
	return secretKey + "=" + v.Secret + ",type=" + string(SecretEnv) + ",target=" + v.Key
}

// secretFileLine is the Secret= line that gives f, a secret file row: its
// three options, always, in one order.
func secretFileLine(f SecretFile) string {
	return fmt.Sprintf("%s=%s,type=%s,target=%s,mode=%04o", secretKey, f.Secret, SecretMount, f.Path, f.Mode)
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

// WithoutSecretFiles returns file without the Secret= lines of type=mount of
// its [Container] section: a node writes each secret file itself, and gives
// Podman no secret for one. Every other byte stays. file must pass Check:
// one that does not parse is a bug, and WithoutSecretFiles panics.
func WithoutSecretFiles(file []byte) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.WithoutSecretFiles: file does not pass Check: " + problems.Error()))
	}
	e := newEditor(lines)
	for i, l := range lines {
		if l.kind == kindAssignment && l.section == containerSection && l.key == secretKey {
			use, _ := parseSecret(l.value)
			e.remove[i] = use.Type == SecretMount
		}
	}
	return e.assemble(len(lines) == 0 || lines[len(lines)-1].eol != nil)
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
