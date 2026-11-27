// Package ist presents instants on the cinema's clock. Everything is stored as
// an absolute time, so this is only about calendar days and display.
package ist

import "time"

// Name is the zone as Postgres knows it.
const Name = "Asia/Kolkata"

// Zone is fixed at +05:30. India has no daylight saving, and a fixed zone needs
// no tzdata in the container image.
var Zone = time.FixedZone("IST", 5*60*60+30*60)

// Date returns the calendar day in IST as YYYY-MM-DD.
func Date(t time.Time) string { return t.In(Zone).Format(time.DateOnly) }

// ShowTime formats like "05 Nov 2026, 08:00 pm".
func ShowTime(t time.Time) string { return t.In(Zone).Format("02 Jan 2006, 03:04 pm") }
