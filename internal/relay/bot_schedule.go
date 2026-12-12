package relay

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// nextDue returns the first plan time strictly after after.
func nextDue(triggers []wire.BotTrigger, tz *time.Location, after time.Time) time.Time {
	local := after.In(tz)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	var next time.Time
	consider := func(t time.Time) bool {
		if !t.After(after) {
			return false
		}
		if next.IsZero() || t.Before(next) {
			next = t
		}
		return true
	}
	for _, trigger := range triggers {
		switch trigger.Kind {
		case "once":
			wall, err := time.Parse("2006-01-02T15:04", trigger.At)
			if err == nil {
				consider(botWallTime(wall, tz))
			}
		case "daily", "weekly":
			clock, err := time.Parse("15:04", trigger.Time)
			if err != nil {
				continue
			}
			for offset := 0; offset <= 7; offset++ {
				date := day.AddDate(0, 0, offset)
				if trigger.Kind == "weekly" && !botOnWeekday(trigger.Weekdays, date.Weekday()) {
					continue
				}
				wall := date.Add(time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute)
				if consider(botWallTime(wall, tz)) {
					break
				}
			}
		case "interval":
			if trigger.EveryMinutes < 60 || trigger.EveryMinutes > 1440 {
				continue
			}
			for offset := 0; offset <= 1; offset++ {
				date := day.AddDate(0, 0, offset)
				found := false
				for minute := 0; minute < 1440; minute += trigger.EveryMinutes {
					if consider(botWallTime(date.Add(time.Duration(minute)*time.Minute), tz)) {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
		}
	}
	return next
}

func botOnWeekday(days []int, weekday time.Weekday) bool {
	for _, day := range days {
		if day%7 == int(weekday) {
			return true
		}
	}
	return false
}

// wall holds the requested calendar fields in UTC. Resolve those fields in the
// account timezone, preferring the earlier instant for a repeated local time.
func botWallTime(wall time.Time, tz *time.Location) time.Time {
	var offsets [3]int
	for i, delta := range []time.Duration{-36 * time.Hour, 0, 36 * time.Hour} {
		_, offsets[i] = wall.Add(delta).In(tz).Zone()
	}
	// A forward transition can skip an entire date, as in Pacific/Apia.
	for minutes := 0; minutes <= 1440; minutes++ {
		var first time.Time
		for _, offset := range offsets {
			candidate := wall.Add(-time.Duration(offset) * time.Second)
			_, actual := candidate.In(tz).Zone()
			if actual == offset && (first.IsZero() || candidate.Before(first)) {
				first = candidate
			}
		}
		if !first.IsZero() {
			return first.UTC()
		}
		wall = wall.Add(time.Minute)
	}
	return time.Time{}
}

func slotKey(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
