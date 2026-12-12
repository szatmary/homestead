package devices

import "fmt"

// Lines returns the AddDevice= values that give a container d, the device s
// shares: an NVIDIA GPU's CDI name alone, as its CDI spec gives the nodes;
// otherwise each node, at its host path, but for serial ports, which are at
// /dev/<share>, or at /dev/<share>-<i>, in order, when there are several, so
// that a replug doesn't move them.
func Lines(s Share, d Device) []string {
	if d.CDI != "" {
		return []string{d.CDI}
	}
	var lines []string
	ports := 0
	for _, n := range d.Nodes {
		if n.Subsystem == "tty" {
			ports++
		}
	}
	i := 0
	for _, n := range d.Nodes {
		switch {
		case n.Subsystem != "tty":
			lines = append(lines, n.Path)
		case ports == 1:
			lines = append(lines, n.Path+":/dev/"+s.Name)
		default:
			lines = append(lines, fmt.Sprintf("%s:/dev/%s-%d", n.Path, s.Name, i))
			i++
		}
	}
	return lines
}
