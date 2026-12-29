package quadlet

import "slices"

// LeaveOut returns file without the lines Allow refuses, so that a file from
// elsewhere can be read into fields, and leftOut, a Problem for each line it
// takes out, in line order: the line's text, but for the values of an
// Environment= line, then what became of it. A named
// volume, Volume=<name>:<path>, becomes a Local folder: its path goes into
// [Homestead] as LocalFolder=<path>, unless the file keeps the path already, and
// its options go. A device, given by AddDevice= or by a source
// under /dev, is given by a Device= line of [Homestead] instead. Any other line
// goes with Allow's reason. A section Allow refuses goes whole, with one
// Problem, at its first header. A file with nothing to take out is out as
// it is.
//
// The error is Problems, at the lines of file, when no fields can be read from
// file even without the lines Allow refuses: those of FieldsFromFile, if it
// can't read file, or else those of Allow. Then out and leftOut are nil.
func LeaveOut(file []byte, dataDirs ...string) (out []byte, leftOut Problems, err error) {
	lines, problems := parse(file)
	if len(problems) == 0 {
		out, leftOut = file, nil
		if refused := refusals(lines, dataDirs); len(refused) > 0 {
			out, leftOut = leaveOut(lines, refused)
		}
		if _, err := readModel(out); err == nil {
			return out, leftOut, nil
		}
	}
	if _, err := readModel(file); err != nil {
		return nil, nil, err
	}
	return nil, nil, Allow(file, dataDirs...)
}

// leaveOut returns the file of lines without the lines refused names, those
// Allow refuses in it, and a Problem for each, as LeaveOut says.
func leaveOut(lines []line, refused []refusal) ([]byte, Problems) {
	header, last := -1, -1 // the indexes of the first [Homestead] header, and of its last assignment
	var kept []string      // the paths with folders: the file's LocalFolder=, NetworkFolder= and ClusterFolder=, then those added
	for i, l := range lines {
		switch {
		case l.section != homesteadSection:
		case l.kind == kindHeader && header < 0:
			header = i
		case l.kind == kindAssignment:
			last = i
			switch l.key {
			case "LocalFolder", "ClusterFolder":
				kept = append(kept, l.value)
			case "NetworkFolder":
				if r, message := parseNetworkFolder(l.value); message == "" {
					kept = append(kept, r.Path)
				}
			}
		}
	}
	e := newEditor(lines)
	var leftOut Problems
	var added []string
	gone := map[string]bool{} // the sections refused
	for _, r := range refused {
		l := lines[r.at]
		e.remove[r.at] = true
		text := l.key + "=" + l.value
		if l.setsVariables() {
			text = l.key + "="
		}
		note := r.reason
		switch path, ok := namedVolumePath(l, r); {
		case l.kind == kindHeader:
			gone[l.section] = true
			text = r.what
		case ok:
			if !slices.Contains(kept, path) {
				kept = append(kept, path)
				added = append(added, localLine(path))
			}
			note = "moved to LocalFolder="
		case r.reason == useDevice || r.reason == devSource:
			note = useDevice
		}
		leftOut = append(leftOut, Problem{l.number, text + ": " + note})
	}
	for i, l := range lines {
		if gone[l.section] {
			e.remove[i] = true
		}
	}
	e.addToHomestead(header, last, added)
	return e.assemble(lines[len(lines)-1].eol != nil), leftOut
}

// namedVolumePath returns the path in the container of l, as mountOf reads
// it, if r refuses l as a named volume, Volume=<name>:<path>[:<options>],
// and the path is one a Local folder can be kept for.
func namedVolumePath(l line, r refusal) (path string, ok bool) {
	if l.key != "Volume" || r.reason != namedVolume {
		return "", false
	}
	m, _ := mountOf(l) // every Volume= mounts something
	return m.destination, checkFolderPath(m.destination, localLine) == ""
}
