package schedule_test

import (
	"slices"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/szatmary/homestead/internal/schedule"
)

func parse(t *testing.T, expr string) schedule.Schedule {
	t.Helper()
	s, err := schedule.Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q) = %v", expr, err)
	}
	return s
}

func location(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func TestParseErrors(t *testing.T) {
	const count = "a schedule is five fields, minute, hour, day of month, month and day of week: this has "
	for expr, want := range map[string]string{
		"":            count + "0",
		"@daily":      count + "1",
		"* * * *":     count + "4",
		"* * * * * *": count + "6",

		"60 * * * *": "minute: 60 is not from 0 to 59",
		"* 24 * * *": "hour: 24 is not from 0 to 23",
		"* * 0 * *":  "day of month: 0 is not from 1 to 31",
		"* * 32 * *": "day of month: 32 is not from 1 to 31",
		"* * * 0 *":  "month: 0 is not from 1 to 12",
		"* * * 13 *": "month: 13 is not from 1 to 12",
		"* * * * 8":  "day of week: 8 is not from 0 to 7",

		"* * * jan *":                  "month: \"jan\" is not a number",
		"* * * * mon-fri":              "day of week: \"mon\" is not a number",
		"-1 * * * *":                   "minute: \"\" is not a number",
		"+1 * * * *":                   "minute: \"+1\" is not a number",
		"1.5 * * * *":                  "minute: \"1.5\" is not a number",
		"** * * * *":                   "minute: \"**\" is not a number",
		"0\n0 * * * *":                 "minute: \"0\\n0\" is not a number",
		"1-2-3 * * * *":                "minute: \"2-3\" is not a number",
		"1- * * * *":                   "minute: \"\" is not a number",
		"1,,2 * * * *":                 "minute: an item of the list is empty",
		"1, * * * *":                   "minute: an item of the list is empty",
		"* ,1 * * *":                   "hour: an item of the list is empty",
		"* 5-3 * * *":                  "hour: the range 5-3 is reversed",
		"* * * * 5-0":                  "day of week: the range 5-0 is reversed",
		"50-60 * * * *":                "minute: 60 is not from 0 to 59",
		"*/0 * * * *":                  "minute: the step of */0 is zero",
		"1-9/0 * * * *":                "minute: the step of 1-9/0 is zero",
		"*/ * * * *":                   "minute: \"\" is not a number",
		"*/2/3 * * * *":                "minute: \"2/3\" is not a number",
		"*/x * * * *":                  "minute: \"x\" is not a number",
		"5/15 * * * *":                 "minute: the step of 5/15 needs * or a range before it",
		"/15 * * * *":                  "minute: \"\" is not a number",
		"1,2,99 * * * *":               "minute: 99 is not from 0 to 59",
		"18446744073709551617 * * * *": "minute: 18446744073709551617 is not from 0 to 59",

		"0 0 31 2 *":          "day of month: no month given has a day 31",
		"0 0 30 2 *":          "day of month: no month given has a day 30",
		"0 0 31 2,4,6,9,11 *": "day of month: no month given has a day 31",
		"0 0 30-31 2 */2":     "day of month: no month given has a day 30",
	} {
		if s, err := schedule.Parse(expr); err == nil || err.Error() != want {
			t.Errorf("Parse(%q) = %v, %v; want %s", expr, s, err, want)
		}
	}
}

// Different ways to write one schedule give the same.
func TestParseAlike(t *testing.T) {
	for _, alike := range [][]string{
		{"0 0 * * 0", "0 0 * * 7", " 00\t0 *  * 0,7 ", "0 0 * * 7-7"},
		{"*/15 * * * *", "0,15,30,45 * * * *", "0-59/15 * * * *", "45,0-30/15,15 * * * *"},
		{"5 * * * *", "5-9/18446744073709551615 * * * *", "5-6/2 * * * *"},
		{"0 0 * * 5-7", "0 0 * * 0,5,6"},
		{"0 9-17/4 * * *", "0 9,13,17 * * *"},
		{"0 0 1 1 *", "0 0 1 1 */1"},
		{"* * * * *", "*,5 * * * *", "0-59 0-23 * 1-12 *"},
	} {
		for _, expr := range alike[1:] {
			if parse(t, expr) != parse(t, alike[0]) {
				t.Errorf("%q isn't as %q", expr, alike[0])
			}
		}
	}
}

// Each schedule from a time, with the times that follow, each with its
// offset from UTC.
func TestNext(t *testing.T) {
	for _, tc := range []struct {
		name, zone, expr, after string
		want                    []string
	}{
		{"every minute", "UTC", "* * * * *", "2026-01-01T10:00:00Z", []string{"2026-01-01T10:01:00Z", "2026-01-01T10:02:00Z"}},
		{"a number", "UTC", "5 * * * *", "2026-01-01T10:00:00Z", []string{"2026-01-01T10:05:00Z", "2026-01-01T11:05:00Z"}},
		{"a list", "UTC", "50,10 4 * * *", "2026-01-01T04:10:00Z", []string{"2026-01-01T04:50:00Z", "2026-01-02T04:10:00Z"}},
		{"a range", "UTC", "0 9-10 * * *", "2026-01-01T00:00:00Z", []string{"2026-01-01T09:00:00Z", "2026-01-01T10:00:00Z", "2026-01-02T09:00:00Z"}},
		{"a step", "UTC", "*/25 * * * *", "2026-01-01T10:00:00Z", []string{"2026-01-01T10:25:00Z", "2026-01-01T10:50:00Z", "2026-01-01T11:00:00Z"}},
		{"a range's step", "UTC", "10-40/20 * * * *", "2026-01-01T10:00:00Z", []string{"2026-01-01T10:10:00Z", "2026-01-01T10:30:00Z", "2026-01-01T11:10:00Z"}},
		{"Sunday as 0", "UTC", "0 0 * * 0", "2026-01-01T00:00:00Z", []string{"2026-01-04T00:00:00Z", "2026-01-11T00:00:00Z"}},
		{"Sunday as 7", "UTC", "0 0 * * 6-7", "2026-01-01T00:00:00Z", []string{"2026-01-03T00:00:00Z", "2026-01-04T00:00:00Z", "2026-01-10T00:00:00Z"}},

		{"strictly after", "UTC", "0 4 * * *", "2026-01-01T04:00:00Z", []string{"2026-01-02T04:00:00Z"}},
		{"just before", "UTC", "0 4 * * *", "2026-01-01T03:59:59.999999999Z", []string{"2026-01-01T04:00:00Z"}},
		{"just after", "UTC", "0 4 * * *", "2026-01-01T04:00:00.000000001Z", []string{"2026-01-02T04:00:00Z"}},
		{"after in another zone", "Asia/Kolkata", "0 4 * * *", "2026-01-01T00:00:00Z", []string{"2026-01-02T04:00:00+05:30"}},

		{"either day", "UTC", "0 0 13 * 5", "2026-02-01T00:00:00Z", []string{"2026-02-06T00:00:00Z", "2026-02-13T00:00:00Z", "2026-02-20T00:00:00Z", "2026-02-27T00:00:00Z", "2026-03-06T00:00:00Z", "2026-03-13T00:00:00Z"}},
		{"either day saves a day that never comes", "UTC", "0 0 31 2 1", "2026-02-20T00:00:00Z", []string{"2026-02-23T00:00:00Z", "2027-02-01T00:00:00Z"}},
		{"a range of all days restricts", "UTC", "0 0 1-31 * 5", "2026-02-01T00:00:00Z", []string{"2026-02-02T00:00:00Z"}},
		{"both days with a step of *", "UTC", "0 0 */2 * 1", "2026-02-01T00:00:00Z", []string{"2026-02-09T00:00:00Z", "2026-02-23T00:00:00Z", "2026-03-09T00:00:00Z"}},
		{"and in the day of week", "UTC", "0 0 13 * */2", "2026-01-01T00:00:00Z", []string{"2026-01-13T00:00:00Z", "2026-06-13T00:00:00Z"}},

		{"29 February", "UTC", "0 0 29 2 *", "2026-01-01T00:00:00Z", []string{"2028-02-29T00:00:00Z", "2032-02-29T00:00:00Z"}},
		{"8 years to 29 February", "UTC", "0 0 29 2 *", "2096-02-29T00:00:00Z", []string{"2104-02-29T00:00:00Z"}},
		{"the 31st", "UTC", "0 0 31 * *", "2026-01-31T00:00:00Z", []string{"2026-03-31T00:00:00Z", "2026-05-31T00:00:00Z", "2026-07-31T00:00:00Z", "2026-08-31T00:00:00Z"}},
		{"a month's end", "UTC", "* * * * *", "2026-02-28T23:59:30Z", []string{"2026-03-01T00:00:00Z"}},
		{"a year's end", "UTC", "* * * * *", "2026-12-31T23:59:00Z", []string{"2027-01-01T00:00:00Z"}},
		{"a month gone by", "UTC", "30 6 1 3 *", "2026-03-01T06:30:00Z", []string{"2027-03-01T06:30:00Z"}},

		{"skipped", "Europe/Paris", "30 2 * * *", "2026-03-28T00:00:00Z", []string{"2026-03-28T02:30:00+01:00", "2026-03-29T03:00:00+02:00", "2026-03-30T02:30:00+02:00"}},
		{"several skipped, and the next matches", "Europe/Paris", "*/20 2,3 * * *", "2026-03-29T00:00:00Z", []string{"2026-03-29T03:00:00+02:00", "2026-03-29T03:20:00+02:00"}},
		{"from within the minute that stands for skipped ones", "Europe/Paris", "30 2 * * *", "2026-03-29T01:00:00.5Z", []string{"2026-03-30T02:30:00+02:00"}},
		{"skipped on the only day", "Europe/Paris", "30 2 29 3 *", "2026-01-01T00:00:00Z", []string{"2026-03-29T03:00:00+02:00", "2027-03-29T02:30:00+02:00"}},
		{"twice", "Europe/Paris", "30 2 * * *", "2026-10-24T12:00:00Z", []string{"2026-10-25T02:30:00+02:00", "2026-10-26T02:30:00+01:00"}},
		{"from the second coming", "Europe/Paris", "30 2 * * *", "2026-10-25T01:10:00Z", []string{"2026-10-26T02:30:00+01:00"}},
		{"hourly, skipped", "Europe/Paris", "0 * * * *", "2026-03-29T00:00:00Z", []string{"2026-03-29T03:00:00+02:00", "2026-03-29T04:00:00+02:00"}},
		{"hourly at the half, skipped", "Europe/Paris", "30 * * * *", "2026-03-29T00:00:00Z", []string{"2026-03-29T01:30:00+01:00", "2026-03-29T03:00:00+02:00", "2026-03-29T03:30:00+02:00"}},
		{"hourly, twice", "Europe/Paris", "0 * * * *", "2026-10-24T23:00:00Z", []string{"2026-10-25T02:00:00+02:00", "2026-10-25T03:00:00+01:00"}},
		{"every minute, skipped", "Europe/Paris", "* * * * *", "2026-03-29T00:58:00Z", []string{"2026-03-29T01:59:00+01:00", "2026-03-29T03:00:00+02:00", "2026-03-29T03:01:00+02:00"}},
		{"every minute, twice", "Europe/Paris", "* * * * *", "2026-10-25T00:58:00Z", []string{"2026-10-25T02:59:00+02:00", "2026-10-25T03:00:00+01:00"}},

		{"skipped", "America/New_York", "30 2 * * *", "2026-03-07T12:00:00Z", []string{"2026-03-08T03:00:00-04:00", "2026-03-09T02:30:00-04:00"}},
		{"twice", "America/New_York", "30 1 * * *", "2026-10-31T12:00:00Z", []string{"2026-11-01T01:30:00-04:00", "2026-11-02T01:30:00-05:00"}},
		{"hourly, twice", "America/New_York", "0 * * * *", "2026-11-01T04:00:00Z", []string{"2026-11-01T01:00:00-04:00", "2026-11-01T02:00:00-05:00"}},

		{"half an hour skipped", "Australia/Lord_Howe", "15 2 * * *", "2026-10-03T00:00:00Z", []string{"2026-10-04T02:30:00+11:00", "2026-10-05T02:15:00+11:00"}},
		{"just past the half hour skipped", "Australia/Lord_Howe", "45 2 * * *", "2026-10-03T00:00:00Z", []string{"2026-10-04T02:45:00+11:00"}},
		{"half an hour twice", "Australia/Lord_Howe", "*/15 * * * *", "2026-04-04T14:15:00Z", []string{"2026-04-05T01:30:00+11:00", "2026-04-05T01:45:00+11:00", "2026-04-05T02:00:00+10:30"}},
		{"midnight skipped", "America/Havana", "0 0 * * *", "2024-03-09T12:00:00Z", []string{"2024-03-10T01:00:00-04:00", "2024-03-11T00:00:00-04:00"}},
		{"midnight twice", "America/Havana", "0 0 * * *", "2024-11-02T12:00:00Z", []string{"2024-11-03T00:00:00-04:00", "2024-11-04T00:00:00-05:00"}},
		{"back into the day before", "America/Sao_Paulo", "30 23,0 * * *", "2018-02-17T12:00:00Z", []string{"2018-02-17T23:30:00-02:00", "2018-02-18T00:30:00-03:00", "2018-02-18T23:30:00-03:00"}},
		{"a day that doesn't exist", "Pacific/Apia", "0 12 30 12 *", "2011-01-01T00:00:00Z", []string{"2011-12-31T00:00:00+14:00", "2012-12-30T12:00:00+14:00"}},
		{"daily across it", "Pacific/Apia", "0 12 * * *", "2011-12-29T00:00:00Z", []string{"2011-12-29T12:00:00-10:00", "2011-12-31T00:00:00+14:00", "2011-12-31T12:00:00+14:00"}},
	} {
		t.Run(tc.zone+" "+tc.name, func(t *testing.T) {
			s, zone := parse(t, tc.expr), location(t, tc.zone)
			at, err := time.Parse(time.RFC3339Nano, tc.after)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				next, ok := s.Next(at, zone)
				if got := next.Format(time.RFC3339Nano); !ok || got != want {
					t.Fatalf("%q after %v = %s, %t; want %s", tc.expr, at, got, ok, want)
				}
				if next.Location() != zone {
					t.Errorf("%q gives a time in %v, want %v", tc.expr, next.Location(), zone)
				}
				at = next
			}
		})
	}
}

// 29 February on a Sunday comes in 2032, and then in 2060.
func TestNextNotWithin8Years(t *testing.T) {
	s := parse(t, "0 0 29 2 */7")
	if next, ok := s.Next(time.Date(2033, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); ok {
		t.Errorf("Next = %v, want none within 8 years", next)
	}
	if next, ok := s.Next(time.Date(2053, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); !ok || next.Year() != 2060 {
		t.Errorf("Next = %v, %t; want one in 2060", next, ok)
	}
}

// wall returns the date and time that t shows, as one in UTC.
func wall(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// Next, again and again across clock changes, gives what someone finds who
// watches the clock minute by minute, and notes each minute that it reaches
// or passes for the first time. So the times only ever increase, and none
// has the wall minute of another. From any time between, Next gives the first
// of them that follows.
func TestNextAsWatchingTheClock(t *testing.T) {
	schedules := map[string]func(time.Time) bool{
		"* * * * *":       func(time.Time) bool { return true },
		"0 * * * *":       func(w time.Time) bool { return w.Minute() == 0 },
		"7-59/20 * * * *": func(w time.Time) bool { return w.Minute()%20 == 7 },
		"30 0-3 * * *":    func(w time.Time) bool { return w.Minute() == 30 && w.Hour() <= 3 },
		"0 0 * * *":       func(w time.Time) bool { return w.Minute() == 0 && w.Hour() == 0 },
		"15 2 */2 * 1,3,7": func(w time.Time) bool {
			return w.Minute() == 15 && w.Hour() == 2 && w.Day()%2 == 1 && slices.Contains([]time.Weekday{0, 1, 3}, w.Weekday())
		},
		"45 23 30 * 6": func(w time.Time) bool {
			return w.Minute() == 45 && w.Hour() == 23 && (w.Day() == 30 || w.Weekday() == time.Saturday)
		},
	}
	for _, change := range []struct{ zone, day string }{
		{"Europe/Paris", "2026-03-29"}, {"Europe/Paris", "2026-10-25"},
		{"America/New_York", "2026-03-08"}, {"America/New_York", "2026-11-01"},
		{"Australia/Lord_Howe", "2026-04-05"}, {"Australia/Lord_Howe", "2026-10-04"},
		{"America/Havana", "2024-03-10"}, {"America/Havana", "2024-11-03"},
		{"America/Sao_Paulo", "2018-02-18"}, {"Pacific/Apia", "2011-12-30"},
		// Kwajalein had one day twice.
		{"Pacific/Kwajalein", "1969-09-30"},
	} {
		zone := location(t, change.zone)
		day, err := time.Parse(time.DateOnly, change.day)
		if err != nil {
			t.Fatal(err)
		}
		from, to := day.Add(-60*time.Hour), day.Add(60*time.Hour)
		for expr, matches := range schedules {
			var want []time.Time
			latest := wall(from.In(zone))
			for at := from.Add(time.Minute); !at.After(to); at = at.Add(time.Minute) {
				reached := false
				for shown := wall(at.In(zone)); latest.Before(shown); {
					latest = latest.Add(time.Minute)
					reached = reached || matches(latest)
				}
				if reached {
					want = append(want, at)
				}
			}

			s := parse(t, expr)
			var got []time.Time
			walls := map[time.Time]bool{}
			for at := from; ; {
				next, ok := s.Next(at, zone)
				if !ok || !next.After(at) {
					t.Fatalf("%s: %q after %v = %v, %t", change.zone, expr, at, next, ok)
				}
				if next.After(to) {
					break
				}
				if walls[wall(next)] {
					t.Errorf("%s: %q gives %v a second time", change.zone, expr, next)
				}
				walls[wall(next)] = true
				got = append(got, next)
				at = next
			}
			if !slices.EqualFunc(got, want, time.Time.Equal) {
				t.Errorf("%s, %s: %q gives\n%v, want\n%v", change.zone, change.day, expr, got, want)
				continue
			}

			for at := from; len(want) > 0; at = at.Add(7*time.Minute + 13*time.Second) {
				for len(want) > 0 && !want[0].After(at) {
					want = want[1:]
				}
				if len(want) == 0 {
					break
				}
				if next, ok := s.Next(at, zone); !ok || !next.Equal(want[0]) {
					t.Fatalf("%s: %q after %v = %v, %t; want %v", change.zone, expr, at.In(zone), next, ok, want[0])
				}
			}
		}
	}
}
