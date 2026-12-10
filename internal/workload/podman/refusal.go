package podman

import (
	"regexp"
	"strings"
)

// The parts of the generator's lines that are no part of the reason (spec
// §6.12).
var (
	// generatorPrefix begins a line when the generator logs through the
	// journal.
	generatorPrefix = regexp.MustCompile(`^quadlet-generator\[\d+\]: `)
	// convertingPrefix begins the line of a file the generator could not
	// convert.
	convertingPrefix = regexp.MustCompile(`^converting "[^"]*": `)
	// loadingPrefix begins the line of a file the generator could not read.
	loadingPrefix = regexp.MustCompile(`^error loading "[^"]*", `)
)

// refusal picks the reason for the file named name, at path, out of the
// standard error of the generator's dry run, by the rules of §6.12. It
// returns "" when the output gives no reason.
func refusal(stderr, name, path string) string {
	var named, others []string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = generatorPrefix.ReplaceAllString(strings.TrimSpace(line), "")
		switch {
		case line == "":
		case strings.Contains(line, `"`+name+`"`) || strings.Contains(line, `"`+path+`"`):
			line = convertingPrefix.ReplaceAllString(line, "")
			line = loadingPrefix.ReplaceAllString(line, "")
			line, _ = strings.CutSuffix(line, " in "+path)
			named = append(named, line)
		case !strings.HasPrefix(line, "Loading source unit file") && !strings.HasPrefix(line, "Warning:"):
			// Not about the file, as far as the line says: its reason only
			// if no line names the file, as when the generator stopped at
			// someone else's file.
			others = append(others, loadingPrefix.ReplaceAllString(line, ""))
		}
	}
	if len(named) > 0 {
		return strings.Join(named, "; ")
	}
	return strings.Join(others, "; ")
}
