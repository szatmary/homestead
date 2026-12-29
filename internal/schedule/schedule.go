// Package schedule reads the five fields of a cron schedule, and finds the
// times it gives in a time zone.
package schedule

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Schedule is the times cron's five fields give. Each field is a set of
// numbers, one bit for each.
type Schedule struct {
	minutes, hours, days, months, weekdays uint64
	// eitherDay is whether a day that matches one of days and weekdays is
	// enough: both are restricted.
	eitherDay bool
}

// field is one of the five: its name, and its lowest and highest numbers.
type field struct {
	name      string
	low, high uint64
}

var (
	minute     = field{"minute", 0, 59}
	hour       = field{"hour", 0, 23}
	dayOfMonth = field{"day of month", 1, 31}
	month      = field{"month", 1, 12}
	dayOfWeek  = field{"day of week", 0, 7}
)

// Parse reads a schedule: minute, hour, day of month, month and day of week,
// separated by spaces or tabs. Each is a list, separated by commas, of
// numbers, ranges as 1-5, and * for all, the last two with a step if need be,
// as */15 or 8-18/2. Sunday is 0 and 7. There are no names, and no @daily.
//
// When both days are restricted, a day that matches either counts, and
// otherwise it must match both. As in Vixie's cron, a field that starts with
// * is unrestricted, */2 as well: "0 0 */2 * 1" is the Mondays with an odd
// date.
//
// A schedule that never comes, as one for 31 February, is an error.
func Parse(expr string) (Schedule, error) {
	texts := strings.FieldsFunc(expr, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(texts) != 5 {
		return Schedule{}, fmt.Errorf("a schedule is five fields, minute, hour, day of month, month and day of week: this has %d", len(texts))
	}
	var s Schedule
	for i, to := range []struct {
		field field
		set   *uint64
	}{{minute, &s.minutes}, {hour, &s.hours}, {dayOfMonth, &s.days}, {month, &s.months}, {dayOfWeek, &s.weekdays}} {
		set, err := to.field.parse(texts[i])
		if err != nil {
			return Schedule{}, fmt.Errorf("%s: %w", to.field.name, err)
		}
		*to.set = set
	}
	if has(s.weekdays, 7) {
		s.weekdays = s.weekdays&^(1<<7) | 1<<0
	}
	s.eitherDay = !strings.HasPrefix(texts[2], "*") && !strings.HasPrefix(texts[4], "*")
	// With either day enough, a day of the week always comes. With both
	// needed, every date falls on each day of the week in some year, if not
	// always within the 8 years of Next: 29 February on a Sunday.
	if first := bits.TrailingZeros64(s.days); !s.eitherDay && first > s.longestMonth() {
		return Schedule{}, fmt.Errorf("%s: no month given has a day %d", dayOfMonth.name, first)
	}
	return s, nil
}

// parse returns the set of numbers that text, a list, gives.
func (f field) parse(text string) (uint64, error) {
	var set uint64
	for item := range strings.SplitSeq(text, ",") {
		if item == "" {
			return 0, errors.New("an item of the list is empty")
		}
		numbers, err := f.parseItem(item)
		if err != nil {
			return 0, err
		}
		set |= numbers
	}
	return set, nil
}

// parseItem returns the set of numbers that one item of a list gives.
func (f field) parseItem(item string) (uint64, error) {
	span, stepText, stepped := strings.Cut(item, "/")
	lowText, highText, ranged := strings.Cut(span, "-")
	low, high := f.low, f.high
	if span != "*" {
		var err error
		if low, err = f.number(lowText); err != nil {
			return 0, err
		}
		high = low
		if ranged {
			if high, err = f.number(highText); err != nil {
				return 0, err
			}
		}
	}
	if low > high {
		return 0, fmt.Errorf("the range %s is reversed", span)
	}
	step := uint64(1)
	if stepped {
		if span != "*" && !ranged {
			return 0, fmt.Errorf("the step of %s needs * or a range before it", item)
		}
		var err error
		if step, err = parseNumber(stepText); err != nil {
			return 0, err
		}
		if step == 0 {
			return 0, fmt.Errorf("the step of %s is zero", item)
		}
	}
	var set uint64
	for n := low; n <= high; n++ {
		if (n-low)%step == 0 {
			set |= 1 << n
		}
	}
	return set, nil
}

// number reads one of the field's numbers.
func (f field) number(text string) (uint64, error) {
	n, err := parseNumber(text)
	if err != nil {
		return 0, err
	}
	if n < f.low || n > f.high {
		return 0, fmt.Errorf("%s is not from %d to %d", text, f.low, f.high)
	}
	return n, nil
}

// parseNumber reads digits. A number too large for a uint64 is the largest
// one, which is as good: it is out of every field, and a step past its end.
func parseNumber(text string) (uint64, error) {
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, fmt.Errorf("%q is not a number", text)
	}
	return n, nil
}

// has reports whether n is in set.
func has(set uint64, n int) bool { return set&(1<<n) != 0 }

// longestMonth returns the number of days of the longest of s's months, in a
// leap year.
func (s Schedule) longestMonth() int {
	longest := 0
	for m := time.January; m <= time.December; m++ {
		if has(s.months, int(m)) {
			longest = max(longest, time.Date(2028, m+1, 0, 0, 0, 0, 0, time.UTC).Day())
		}
	}
	return longest
}

// Next returns the first time of the schedule after, and not at, the time
// after: a whole minute, in zone. It is false when none comes within 8
// years, the longest there can be between two 29ths of February.
//
// A minute of the schedule comes when zone's clock first shows it or a later
// one. So when the clock is put ahead, the minutes it skips come together,
// once, at the first that exists: 02:30 comes at 03:00 on a day that goes
// from 02:00 to 03:00, and so do 02:45 and 03:00 itself. When it is put back,
// the minutes that come twice count the first time alone.
//
// A schedule of every hour or every few minutes thus goes on as ever when the
// clock is put ahead, and rests when it is put back, until the clock is past
// where it was: every minute rests for the hour that repeats, and there are
// two hours from 02:00 to 03:00.
func (s Schedule) Next(after time.Time, zone *time.Location) (time.Time, bool) {
	shown := wallClock(after.In(zone))
	limit := shown.AddDate(8, 0, 0)
	for wall := shown.Truncate(time.Minute); ; wall = wall.Add(time.Minute) {
		var ok bool
		if wall, ok = s.match(wall, limit); !ok {
			return time.Time{}, false
		}
		// One that isn't after is the minute of after itself, or one that
		// comes for the second time.
		if at := firstShown(wall, zone); at.After(after) {
			return at, true
		}
	}
}

// match returns the first minute from wall to limit that the fields match,
// if there is one. All are times of a wall clock, written as UTC.
func (s Schedule) match(wall, limit time.Time) (time.Time, bool) {
	for !wall.After(limit) {
		year, month, day := wall.Date()
		switch {
		case !has(s.months, int(month)):
			wall = time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.matchDay(day, wall.Weekday()):
			wall = time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
		case !has(s.hours, wall.Hour()):
			wall = wall.Truncate(time.Hour).Add(time.Hour)
		case !has(s.minutes, wall.Minute()):
			wall = wall.Add(time.Minute)
		default:
			return wall, true
		}
	}
	return time.Time{}, false
}

// matchDay reports whether a day of the month that is that day of the week
// matches.
func (s Schedule) matchDay(day int, weekday time.Weekday) bool {
	inDays, inWeekdays := has(s.days, day), has(s.weekdays, int(weekday))
	if s.eitherDay {
		return inDays || inWeekdays
	}
	return inDays && inWeekdays
}

// wallClock returns the date and time that t shows in its zone, as a time in
// UTC.
func wallClock(t time.Time) time.Time {
	_, offset := t.Zone()
	return t.UTC().Add(time.Duration(offset) * time.Second)
}

// firstShown returns the first time zone's clock shows wall or later. That is
// a whole minute if wall is, as no zone's offset has had seconds since 1972.
func firstShown(wall time.Time, zone *time.Location) time.Time {
	// No zone is a day from UTC, so a day before, no clock has shown wall.
	at := wall.AddDate(0, 0, -1).In(zone)
	for {
		if !wallClock(at).Before(wall) {
			return at
		}
		// at is before wall: it comes while this offset lasts, or the next
		// offset is to be tried from its start.
		shows := at.Add(wall.Sub(wallClock(at)))
		_, end := at.ZoneBounds()
		if end.IsZero() || shows.Before(end) {
			return shows
		}
		at = end
	}
}
