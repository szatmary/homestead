package workload

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
)

// errOtherValue is Blanker's error for a lookup that gives a value of
// another ID than the run was given: which value the run had is not known.
var errOtherValue = errors.New("workload: the lookup gives a value of another ID than the run was given")

// secretRedaction stands in a container's lines for a secret's value.
const secretRedaction = "••••"

// minFileLineBlanked is the fewest characters other than white space that
// a line of a file secret's value holds for Blanker to blank it, when the
// value has more than one line that is not blank: a shorter one, such as a
// JSON file's { or ], would wipe those characters from the whole report. A
// value of one such line is the secret itself, blanked however short.
const minFileLineBlanked = 8

// Blanker looks up the value of each secret that uses names, once, and
// returns blank, which returns lines with each of those values replaced by
// secretRedaction, wherever it appears: each line of the value, since a log
// splits one that spans lines. The values live only as long as blank. Its
// error is the lookup's, if one fails, a *ValueLostError among them; or
// errOtherValue for a lookup that gives a value of another ID than uses
// names, as on a node that holds a store between a secret's change and its
// new list. A line of a value that holds only white space is not blanked,
// nor, in a file's value of more than one other line, a line with fewer than
// minFileLineBlanked characters other than white space, nor a value printed
// encoded, as in base64, which is not found.
func Blanker(ctx context.Context, v SecretValues, uses []SecretUse) (func(lines []string) []string, error) {
	pieces, err := secretPieces(ctx, v, uses)
	if err != nil {
		return nil, err
	}
	return blankPieces(pieces), nil
}

// secretPieces looks up the value of each secret that uses names, and
// returns the text of each that is to be blanked. Its error, and the lines
// it leaves out, are as Blanker says.
func secretPieces(ctx context.Context, v SecretValues, uses []SecretUse) ([]string, error) {
	var pieces []string
	for _, use := range uses {
		value, valueID, err := v.Value(ctx, use.Name)
		if err != nil {
			return nil, err
		}
		if valueID != use.ValueID {
			return nil, errOtherValue
		}
		var lines []string // the value's, but for blank ones
		for line := range strings.Lines(string(value)) {
			if line = strings.TrimRight(line, "\r\n"); nonSpace(line) > 0 {
				lines = append(lines, line)
			}
		}
		if use.File && len(lines) > 1 {
			lines = slices.DeleteFunc(lines, func(line string) bool { return nonSpace(line) < minFileLineBlanked })
		}
		pieces = append(pieces, lines...)
	}
	return pieces, nil
}

// blankPieces returns the func that replaces each of pieces, wherever a
// line holds it, by secretRedaction.
func blankPieces(pieces []string) func(lines []string) []string {
	// Where two start at the same place, the longer is replaced.
	pieces = slices.SortedFunc(slices.Values(pieces), func(a, b string) int { return len(b) - len(a) })
	oldNew := make([]string, 0, 2*len(pieces))
	for _, piece := range pieces {
		oldNew = append(oldNew, piece, secretRedaction)
	}
	replacer := strings.NewReplacer(oldNew...)
	return func(lines []string) []string {
		out := make([]string, len(lines))
		for i, line := range lines {
			out[i] = replacer.Replace(line)
		}
		return out
	}
}

// nonSpace returns how many characters of s are other than white space.
func nonSpace(s string) int {
	n := 0
	for _, c := range s {
		if !unicode.IsSpace(c) {
			n++
		}
	}
	return n
}
