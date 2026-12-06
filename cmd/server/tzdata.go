package main

// Embed the IANA time zone database in the binary.
//
// go-ical resolves the TZID of an iCalendar date with time.LoadLocation
// (ical.go), so an event sent as "DTSTART;TZID=Europe/Madrid" needs a zone
// database at run time. Embedding it keeps the image base-independent: the
// container ships no tzdata package and the binary still resolves every IANA
// zone, which is what makes time-range REPORTs correct for non-UTC clients.
//
// The cost is a few hundred KiB of binary. Removing this import is only safe
// if every client sends UTC-only dates.
import _ "time/tzdata"
