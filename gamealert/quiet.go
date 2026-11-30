package gamealert

import (
	"time"
	// The image may carry no zoneinfo: the user's own time zone must still load.
	_ "time/tzdata"
)

// inQuiet — is `now` inside the user's quiet hours? `from` / `to` are minutes
// of the day (0…1439) on the user's OWN clock (`tz`, an IANA name). A window
// that crosses midnight (23:00 → 09:00) is fine; from == to means no window.
func inQuiet(now time.Time, tz string, from, to int) bool {
	if from == to {
		return false
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.UTC
	}
	local := now.In(loc)
	minute := local.Hour()*60 + local.Minute()
	if from < to {
		return minute >= from && minute < to
	}
	return minute >= from || minute < to
}

// validZone — an IANA name this process can load (≤ 64 chars).
func validZone(tz string) bool {
	if tz == "" || len(tz) > 64 {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}
