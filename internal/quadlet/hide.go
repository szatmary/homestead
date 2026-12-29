package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Hidden stands for the value of a variable in a file whose values are kept
// from its reader (HideEnvironment).
const Hidden = "<hidden>"

// HideEnvironment returns file with Hidden in place of the value of each
// variable that an Environment= line sets, in any section: every word such
// a line sets a variable with is written NAME=<hidden>, with none of the
// quotes and line breaks the value had. Every other byte stays.
// RestoreEnvironment undoes it. The error is Problems, which show no value,
// if file is not a unit file or a line's words can't be read, as no file
// that passes Check is.
func HideEnvironment(file []byte) ([]byte, error) {
	if !utf8.Valid(file) {
		return nil, Problems{{0, "the file is not valid UTF-8"}}
	}
	lines, problems := parse(file)
	var out []byte
	for _, l := range lines {
		words, err := l.environment()
		if err != nil {
			problems = append(problems, Problem{l.number, err.Error()})
			continue
		}
		out = append(out, l.withWords(words, func(k int) string { return words[k].env.Key + "=" + Hidden })...)
	}
	if len(problems) > 0 {
		sortProblems(problems)
		return nil, problems
	}
	return out, nil
}

// RestoreEnvironment returns file with each NAME=<hidden> of its
// Environment= lines written as stored, the file HideEnvironment hid the
// values of, sets NAME in the same section, quotes and line breaks
// included: a file that comes back as it was shown is stored byte for byte.
// A new file has no stored one: stored is then empty.
//
// Where stored sets NAME several times to different values, file must set it
// as often: each setting then stands for the one in its place. The error is
// Problems, none of which shows a value: for a variable stored doesn't set,
// or sets another number of times, and for Hidden anywhere but as a
// variable's whole value, unless that line stands in stored too. Anything
// else wrong with file is left for Check to say. stored must be a unit
// file, as it is once it passed Check.
func RestoreEnvironment(file, stored []byte) ([]byte, error) {
	was, problems := environmentOf(stored)
	if len(problems) > 0 {
		return nil, fmt.Errorf("the stored file can't be read: %w", problems)
	}
	is, unread := environmentOf(file)
	unreadAt := map[int]bool{}
	for _, p := range unread {
		// Only a line that holds Hidden matters here.
		if bytes.Contains(is.lineAt(p.Line).raw, []byte(Hidden)) {
			problems = append(problems, p)
			unreadAt[p.Line] = true
		}
	}

	knownRests := map[string]bool{} // the text beside the variables of each stored line
	for i, l := range was.lines {
		knownRests[l.rest(was.words[i])] = true
	}
	var out []byte
	seen := map[variable]int{} // how many settings of each came before
	for i, l := range is.lines {
		words := is.words[i]
		if rest := l.rest(words); strings.Contains(rest, Hidden) && !knownRests[rest] && !unreadAt[l.number] {
			problems = append(problems, Problem{l.number, Hidden + " may only be the whole value of a variable of an Environment= line"})
		}
		texts := make([]string, len(words))
		for k, w := range words {
			v := variable{l.section, w.env.Key}
			nth := seen[v]
			seen[v]++
			switch {
			case w.env.Value == Hidden:
				text, err := was.setting(v, nth, is.count(v))
				if err != nil {
					problems = append(problems, Problem{l.number, err.Error()})
				}
				texts[k] = text
			case strings.Contains(w.env.Value, Hidden):
				problems = append(problems, Problem{l.number, fmt.Sprintf("%s: %s may only be a variable's whole value", v.name, Hidden)})
			default:
				texts[k] = l.source(w)
			}
		}
		out = append(out, l.withWords(words, func(k int) string { return texts[k] })...)
	}
	if len(problems) > 0 {
		sortProblems(problems)
		return nil, problems
	}
	return out, nil
}

// variable is a variable that the Environment= lines of a section set.
type variable struct{ section, name string }

// setting is one place where a file sets a variable.
type setting struct{ value, source string } // the value, and its word as written

// environmentLines is a file, with the variables its Environment= lines set.
type environmentLines struct {
	lines    []line
	words    [][]environmentWord    // of each line; none for one that is no Environment= line
	settings map[variable][]setting // in file order
}

// environmentOf reads file, with a Problem for each line it can't.
func environmentOf(file []byte) (environmentLines, Problems) {
	lines, problems := parse(file)
	e := environmentLines{lines: lines, words: make([][]environmentWord, len(lines)), settings: map[variable][]setting{}}
	for i, l := range lines {
		words, err := l.environment()
		if err != nil {
			problems = append(problems, Problem{l.number, err.Error()})
			continue
		}
		e.words[i] = words
		for _, w := range words {
			v := variable{l.section, w.env.Key}
			e.settings[v] = append(e.settings[v], setting{w.env.Value, l.source(w)})
		}
	}
	return e, problems
}

// lineAt returns the line that covers the physical line number.
func (e environmentLines) lineAt(number int) line {
	for _, l := range e.lines {
		if number < l.number+l.span {
			return l
		}
	}
	panic(fmt.Sprintf("quadlet: the file has no line %d", number))
}

// count returns how many times the file sets v.
func (e environmentLines) count(v variable) int { return len(e.settings[v]) }

// setting returns the word that sets v as the file writes it: the nth, from
// 0, for a file that sets v count times too, or the last, where every one
// sets the same value.
func (e environmentLines) setting(v variable, nth, count int) (string, error) {
	all := e.settings[v]
	if len(all) == 0 {
		return "", fmt.Errorf("%s=%s stands for a stored value, and the stored file sets no %s in [%s]: write its value", v.name, Hidden, v.name, v.section)
	}
	if count == len(all) {
		return all[nth].source, nil
	}
	last := all[len(all)-1]
	for _, s := range all {
		if s.value != last.value {
			return "", fmt.Errorf("%s=%s stands for a stored value, and the stored file sets %s %d times, not %d: set it as often, or write its value", v.name, Hidden, v.name, len(all), count)
		}
	}
	return last.source, nil
}

// environment returns the words of l if it is an Environment= line, in any
// section, and none otherwise.
func (l line) environment() ([]environmentWord, error) {
	if l.kind != kindAssignment || l.key != environmentKey {
		return nil, nil
	}
	words, err := environmentWords(l.value)
	if err != nil {
		return nil, errors.New(environmentKey + "=: " + err.Error())
	}
	return words, nil
}

// wordSpan returns the bytes of l.raw that w, a word of its value, is written
// in. A word starts and ends with a byte of the file, never with the space
// that joins two physical lines.
func (l line) wordSpan(w environmentWord) (start, end int) {
	return l.rawAt(w.start), l.rawAt(w.end-1) + 1
}

// source returns w, a word of l's value, as the file writes it.
func (l line) source(w environmentWord) string {
	start, end := l.wordSpan(w)
	return string(l.raw[start:end])
}

// withWords returns the bytes of l with text(k) in place of the kth of
// words, the words of its value.
func (l line) withWords(words []environmentWord, text func(k int) string) []byte {
	var out []byte
	at := 0
	for k, w := range words {
		start, end := l.wordSpan(w)
		out = append(out, l.raw[at:start]...)
		out = append(out, text(k)...)
		at = end
	}
	return append(out, l.raw[at:]...)
}

// rest returns the text of l beside words, the words of its value.
func (l line) rest(words []environmentWord) string {
	return string(l.withWords(words, func(int) string { return "" }))
}
