package helperpolicy

import (
	"fmt"
	"time"

	// Embed zoneinfo so validation does not depend on the host having a
	// zoneinfo tree. DST transitions are not special-cased: a window is
	// evaluated in the named zone's civil clock.
	_ "time/tzdata"
)

// WindowContains reports whether t falls inside any maintenance window.
// An empty window list means tracked work is not restricted. The end minute
// is exclusive. A window whose end is earlier than its start wraps past midnight.
func (p Policy) WindowContains(t time.Time) (bool, error) {
	if len(p.Windows) == 0 {
		return true, nil
	}
	for _, w := range p.Windows {
		loc, err := time.LoadLocation(w.TimeZone)
		if err != nil {
			return false, fmt.Errorf("windows time zone: %w", err)
		}
		local := t.In(loc)
		if !dayListed(w.Days, local.Weekday()) {
			continue
		}
		mins := local.Hour()*60 + local.Minute()
		start, err := clockMinutes(w.Start)
		if err != nil {
			return false, err
		}
		end, err := clockMinutes(w.End)
		if err != nil {
			return false, err
		}
		if start < end {
			if mins >= start && mins < end {
				return true, nil
			}
			continue
		}
		if mins >= start || mins < end {
			return true, nil
		}
	}
	return false, nil
}

func dayListed(days []string, wd time.Weekday) bool {
	name := [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}[wd]
	for _, d := range days {
		if d == name {
			return true
		}
	}
	return false
}

func clockMinutes(s string) (int, error) {
	if !clockRE.MatchString(s) {
		return 0, fmt.Errorf("clock %q", capToken(s))
	}
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil {
		return 0, err
	}
	return h*60 + m, nil
}
