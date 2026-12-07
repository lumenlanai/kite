package cnworkday

import (
	"embed"
	"encoding/json"
	"time"
)

//go:embed data/*.json
var data embed.FS

// Calendar contains official exceptions; unknown years use the weekday rule.
type Calendar struct {
	holidays, workdays map[string]bool
	years              map[int]bool
}

func Default() *Calendar {
	c := &Calendar{holidays: map[string]bool{}, workdays: map[string]bool{}, years: map[int]bool{}}
	entries, err := data.ReadDir("data")
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		body, err := data.ReadFile("data/" + entry.Name())
		if err != nil {
			panic(err)
		}
		var row struct {
			Year               int
			Holidays, Workdays []string
		}
		if err := json.Unmarshal(body, &row); err != nil {
			panic(err)
		}
		c.years[row.Year] = true
		for _, d := range row.Holidays {
			c.holidays[d] = true
		}
		for _, d := range row.Workdays {
			c.workdays[d] = true
		}
	}
	return c
}

func (c *Calendar) Workday(day time.Time) (workday bool, official bool) {
	workday = day.Weekday() != time.Saturday && day.Weekday() != time.Sunday
	if c == nil || !c.years[day.Year()] {
		return workday, false
	}
	d := day.Format("2006-01-02")
	if c.workdays[d] {
		return true, true
	}
	if c.holidays[d] {
		return false, true
	}
	return workday, true
}
