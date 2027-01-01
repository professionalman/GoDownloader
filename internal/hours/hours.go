// Package hours says at which times of the week downloads may run.
package hours

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Hours are the times at which downloads may run, in local time. The zero value allows every time.
type Hours struct {
	Enabled bool   `json:"enabled"`
	From    string `json:"from"` // "23:00"
	To      string `json:"to"`   // "07:00" is on the next day when it is not later than From
	Days    []int  `json:"days"` // the days on which From is, 0 is Sunday
}

// Default is what the settings show before somebody changes them: every night, but switched off.
func Default() Hours {
	return Hours{From: "23:00", To: "07:00", Days: []int{0, 1, 2, 3, 4, 5, 6}}
}

// String is a short description, for example "23:00-07:00 from Mon Tue".
func (h Hours) String() string {
	if !h.Enabled {
		return "always"
	}
	days := make([]string, 0, len(h.Days))
	for _, d := range h.Days {
		days = append(days, time.Weekday(d).String()[:3])
	}
	return h.From + "-" + h.To + " from " + strings.Join(days, " ")
}

// Validate reports what is wrong with the times, also while they are switched off.
func (h Hours) Validate() error {
	for _, clock := range []string{h.From, h.To} {
		if _, err := time.Parse("15:04", clock); err != nil {
			return fmt.Errorf("%q is not a time like 23:00", clock)
		}
	}
	if len(h.Days) == 0 {
		return errors.New("choose at least one day")
	}
	for i, d := range h.Days {
		if d < 0 || d > 6 || slices.Contains(h.Days[:i], d) {
			return errors.New("the days must be different numbers from 0 (Sunday) to 6")
		}
	}
	return nil
}

// period is the one that begins on the day of t, shifted by some days. ok is false when none begins on that day.
func (h Hours) period(t time.Time, shift int) (from, to time.Time, ok bool) {
	begin, err1 := time.Parse("15:04", h.From)
	end, err2 := time.Parse("15:04", h.To)
	if err1 != nil || err2 != nil {
		return from, to, false
	}
	y, m, d := t.Date()
	from = time.Date(y, m, d+shift, begin.Hour(), begin.Minute(), 0, 0, t.Location())
	if !end.After(begin) {
		shift++
	}
	to = time.Date(y, m, d+shift, end.Hour(), end.Minute(), 0, 0, t.Location())
	return from, to, slices.Contains(h.Days, int(from.Weekday()))
}

// Open reports whether downloads may run at t.
func (h Hours) Open(t time.Time) bool {
	if !h.Enabled {
		return true
	}
	for _, shift := range []int{-1, 0} { // the period that began yesterday may still go on
		if from, to, ok := h.period(t, shift); ok && !t.Before(from) && t.Before(to) {
			return true
		}
	}
	return false
}

// Next returns when the next period after t begins. It is the zero time when downloads may always run.
func (h Hours) Next(t time.Time) time.Time {
	if h.Enabled {
		for shift := range 8 { // the only day may be today, a week later
			if from, _, ok := h.period(t, shift); ok && from.After(t) {
				return from
			}
		}
	}
	return time.Time{}
}
