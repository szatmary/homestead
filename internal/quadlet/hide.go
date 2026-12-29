package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Hidden stands for the value of a variable in a file whose values are kept
// from its reader (HideEnvironment).
const Hidden = "<hidden>"

// HideEnvironment returns file with Hidden in place of the value of each
// variable that an Environment= line sets, in any section: every word such
// a line sets a variable with is written NAME=<hidden>, with none of the
// quotes and line breaks the value had. A commented-out Environment= line is
// hidden so too, as # Environment=NAME=<hidden>, or as # Environment=<hidden>
// where its variables can't be read, with the comment lines a backslash
// continues it onto; and so is a commented-out part of an Environment= line.
// Every other byte stays. RestoreEnvironment undoes it. The error is
// Problems, which show no value, if file is not a unit file, or if the words
// of a line can't be read. No file that passes both Check and Allow has such a line;
// Check alone lets one through outside [Container].
func HideEnvironment(file []byte) ([]byte, error) {
	if !utf8.Valid(file) {
		return nil, Problems{{0, "the file is not valid UTF-8"}}
	}
	e, problems := environmentOf(file)
	if len(problems) > 0 {
		sortProblems(problems)
		return nil, problems
	}
	return e.with(func(h hole) string { return h.shown }), nil
}

// RestoreEnvironment returns file with each NAME=<hidden> of its
// Environment= lines written as stored, the file HideEnvironment hid the
// values of, sets NAME in the same section, quotes and line breaks
// included: a file that comes back as it was shown is stored byte for byte.
// A new file has no stored one: stored is then empty.
//
// Where stored sets NAME several times to different values, file must set it
// as often: each setting then stands for the one in its place. A hidden
// comment stands for the stored comment of its section that is shown the same,
// and where several are, file must hold as many, unless they are all alike.
// A line that sets a variable never takes the value of a comment, nor a
// comment that of a line.
//
// The error is Problems, none of which shows a value: for what stands for
// nothing stored, or for one of several, and for Hidden anywhere else,
// unless that line stands in stored too. Anything else wrong with file is
// left for Check to say. stored must be a unit file, as it is once it passed
// Check.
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
	knownRests := map[string]bool{} // the text beside the holes of each stored line
	for _, rest := range was.rests() {
		knownRests[rest] = true
	}
	for i, rest := range is.rests() {
		if number := is.lines[i].number; strings.Contains(rest, Hidden) && !knownRests[rest] && !unreadAt[number] {
			problems = append(problems, Problem{number, Hidden + " may only be the whole value of a variable of an Environment= line"})
		}
	}

	seen := map[variable]int{}        // how many settings of each came before
	seenComments := map[comment]int{} // likewise, of the hidden comments
	out := is.with(func(h hole) string {
		source := string(file[h.start:h.end])
		var text string
		var err error
		if h.comment {
			if !strings.Contains(source, Hidden) {
				return source
			}
			c := comment{h.section, source}
			nth := seenComments[c]
			seenComments[c]++
			text, err = was.commentFor(c, nth, is.sameComments(c))
		} else {
			v := variable{h.section, h.env.Key}
			nth := seen[v]
			seen[v]++
			switch {
			case h.env.Value == Hidden:
				text, err = was.settingFor(v, nth, len(is.settings[v]))
			case strings.Contains(h.env.Value, Hidden), strings.Contains(source, Hidden):
				err = fmt.Errorf("%s: %s may only be a variable's whole value", v.name, Hidden)
			default:
				text = source
			}
		}
		if err != nil {
			problems = append(problems, Problem{h.line, err.Error()})
		}
		return text
	})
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

// comment is a hidden comment of a section, as it is shown.
type comment struct{ section, shown string }

// hole is what HideEnvironment hides: a word that sets a variable, or a
// comment.
type hole struct {
	span           // in the file
	line    int    // the number of its line
	section string // the section it is in
	shown   string // what is shown in its place
	comment bool
	env     EnvVar // the variable a word sets
}

// environmentFile is a file, with what HideEnvironment hides of it.
type environmentFile struct {
	file     []byte
	lines    []line
	holes    []hole // in file order; none lies in another
	settings map[variable][]setting
	comments map[comment][]string // the hidden comments, each as written
}

// environmentOf reads file, with a Problem for each line it can't.
func environmentOf(file []byte) (environmentFile, Problems) {
	lines, problems := parse(file)
	e := environmentFile{file: file, lines: lines, settings: map[variable][]setting{}, comments: map[comment][]string{}}
	var comments []commentLine
	at := 0
	for _, l := range lines {
		words, err := l.environment()
		if err != nil {
			problems = append(problems, Problem{l.number, err.Error()})
		}
		var spans []span
		for _, w := range words {
			in := span{at + l.rawAt(w.start), at + l.rawAt(w.end-1) + 1}
			spans = append(spans, in)
			e.holes = append(e.holes, hole{span: in, line: l.number, section: l.section, shown: w.env.Key + "=" + Hidden, env: w.env})
			v := variable{l.section, w.env.Key}
			e.settings[v] = append(e.settings[v], setting{w.env.Value, string(file[in.start:in.end])})
		}
		for _, c := range l.comments {
			c = span{at + c.start, at + c.end}
			// A comment between the lines of a value is hidden with it.
			if !slices.ContainsFunc(spans, func(w span) bool { return w.start < c.start && c.end < w.end }) {
				comments = append(comments, commentLine{c, l.section, l.setsVariables()})
			}
		}
		at += len(l.raw)
	}
	for _, h := range commentHoles(file, comments) {
		e.holes = append(e.holes, h)
		c := comment{h.section, h.shown}
		e.comments[c] = append(e.comments[c], string(file[h.start:h.end]))
	}
	slices.SortFunc(e.holes, func(a, b hole) int { return a.start - b.start })
	return e, problems
}

// commentLine is one physical line that is a comment.
type commentLine struct {
	span    // in the file, trimmed
	section string
	within  bool // it stands between the lines of an Environment= line
}

// commentHoles returns the hole of each commented-out Environment= line of
// comments, and of each commented-out part of an Environment= line, with
// the comments right below that its backslashes continue it onto. One that
// sets nothing is none.
func commentHoles(file []byte, comments []commentLine) []hole {
	var holes []hole
	for i := 0; i < len(comments); i++ {
		first := comments[i]
		prefix, ok := commentedOut(string(file[first.start:first.end]), first.within)
		if !ok {
			continue
		}
		h := hole{span: first.span, line: 1 + bytes.Count(file[:first.start], []byte("\n")), section: first.section, comment: true}
		text := string(file[first.start+len(prefix) : first.end])
		var value strings.Builder
		for {
			line, continued := strings.CutSuffix(text, `\`)
			value.WriteString(line)
			if !continued || i+1 == len(comments) || bytes.Count(file[h.end:comments[i+1].start], []byte("\n")) != 1 {
				break
			}
			i++
			h.end = comments[i].end
			text = strings.TrimLeftFunc(string(file[comments[i].start:h.end]), isCommentMark)
		}
		words, err := environmentWords(value.String())
		switch {
		case err != nil:
			h.shown = prefix + Hidden
		case len(words) == 0:
			continue
		default:
			names := make([]string, len(words))
			for k, w := range words {
				names[k] = w.env.Key + "=" + Hidden
			}
			h.shown = prefix + strings.Join(names, " ")
		}
		holes = append(holes, h)
	}
	return holes
}

// commentedOut says whether text, a comment, is an Environment= line
// commented out, or stands within such a line, where any may be a part of one
// commented out, and returns the text before its value.
func commentedOut(text string, within bool) (prefix string, ok bool) {
	rest := strings.TrimLeftFunc(text, isCommentMark)
	key, value, ok := strings.Cut(rest, "=")
	if ok && strings.TrimSpace(key) == environmentKey {
		return text[:len(text)-len(strings.TrimLeftFunc(value, unicode.IsSpace))], true
	}
	return text[:len(text)-len(rest)], within && rest != ""
}

// isCommentMark says whether r may stand before the text of a comment, which
// may be commented out more than once.
func isCommentMark(r rune) bool { return r == '#' || r == ';' || unicode.IsSpace(r) }

// lineAt returns the line that covers the physical line number.
func (e environmentFile) lineAt(number int) line {
	for _, l := range e.lines {
		if number < l.number+l.span {
			return l
		}
	}
	panic(fmt.Sprintf("quadlet: the file has no line %d", number))
}

// with returns the file with text(h) in place of each hole h, in order.
func (e environmentFile) with(text func(hole) string) []byte {
	var out []byte
	at := 0
	for _, h := range e.holes {
		out = append(out, e.file[at:h.start]...)
		out = append(out, text(h)...)
		at = h.end
	}
	return append(out, e.file[at:]...)
}

// rests returns the text of each line beside the holes.
func (e environmentFile) rests() []string {
	rests := make([]string, len(e.lines))
	holes := e.holes
	start := 0
	for i, l := range e.lines {
		end := start + len(l.raw)
		var rest []byte
		for at := start; at < end; {
			for len(holes) > 0 && holes[0].end <= at {
				holes = holes[1:]
			}
			next := end
			if len(holes) > 0 && holes[0].start < end {
				if holes[0].start <= at {
					at = min(holes[0].end, end)
					continue
				}
				next = holes[0].start
			}
			rest = append(rest, e.file[at:next]...)
			at = next
		}
		rests[i] = string(rest)
		start = end
	}
	return rests
}

// settingFor returns the word that sets v as the file writes it: the nth,
// from 0, for a file that sets v count times too, or the last, where every
// one sets the same value.
func (e environmentFile) settingFor(v variable, nth, count int) (string, error) {
	all := e.settings[v]
	if len(all) == 0 {
		return "", fmt.Errorf("%s=%s stands for a stored value, and the stored file sets no %s in [%s]: keep the name it is stored under, or have a person set %[1]s, or a secret for it", v.name, Hidden, v.name, v.section)
	}
	if count == len(all) {
		return all[nth].source, nil
	}
	last := all[len(all)-1]
	for _, s := range all {
		if s.value != last.value {
			return "", fmt.Errorf("%s=%s stands for a stored value, and the stored file sets %s %d times, not %d: set it as often, or have a person set it", v.name, Hidden, v.name, len(all), count)
		}
	}
	return last.source, nil
}

// sameComments returns how many hidden comments of c's section the file
// writes as c is shown.
func (e environmentFile) sameComments(c comment) int {
	count := 0
	for _, source := range e.comments[c] {
		if source == c.shown {
			count++
		}
	}
	return count
}

// commentFor returns the comment that is shown as c, as the file writes it:
// the nth, from 0, for a file that has count of them too, or any, for one
// that has fewer, where all are alike.
func (e environmentFile) commentFor(c comment, nth, count int) (string, error) {
	all := e.comments[c]
	switch {
	case len(all) == 0:
		return "", fmt.Errorf("the comment stands for a stored one, and [%s] of the stored file has none that is shown so: write it as it was shown, or delete it", c.section)
	case count == len(all), count < len(all) && !slices.ContainsFunc(all, func(s string) bool { return s != all[0] }):
		return all[nth], nil
	}
	return "", fmt.Errorf("the comment stands for a stored one, and [%s] of the stored file has %d that are shown so, not %d: keep as many, or delete them all", c.section, len(all), count)
}

// setsVariables says whether l is an Environment= line, in any section, or was
// meant as one: Quadlet knows no key with a no-break space at its end, and
// what follows is a value all the same.
func (l line) setsVariables() bool {
	return l.kind == kindAssignment && strings.TrimSpace(l.key) == environmentKey
}

// environment returns the words of l if it sets variables, and none
// otherwise.
func (l line) environment() ([]environmentWord, error) {
	if !l.setsVariables() {
		return nil, nil
	}
	words, err := environmentWords(l.value)
	if err != nil {
		return nil, errors.New(environmentKey + "=: " + err.Error())
	}
	return words, nil
}
