// Package bytesize writes a size in bytes in words, as the web page writes
// one (bytes in web/src/lib/format.ts), for the Doctor's rows and the
// command-line tool.
package bytesize

import (
	"math"
	"strconv"
)

// Words is n bytes in decimal units: one decimal place below 10 ("6.1G"),
// whole numbers from 10 ("16G"), and never a trailing ".0".
func Words(n uint64) string {
	const units = "BKMGTPE"
	value, unit := float64(n), 0
	for rounded(value, unit) >= 1000 && unit < len(units)-1 {
		value /= 1000
		unit++
	}
	return strconv.FormatFloat(rounded(value, unit), 'f', -1, 64) + units[unit:unit+1]
}

// rounded is value of a unit as Words writes it: whole bytes; one decimal
// place below 10 of a larger unit; whole numbers from 10.
func rounded(value float64, unit int) float64 {
	if unit == 0 || value >= 10 {
		return math.Round(value)
	}
	return math.Round(value*10) / 10
}
