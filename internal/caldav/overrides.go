package caldav

import (
	"bytes"

	"github.com/emersion/go-ical"
	webdavcaldav "github.com/emersion/go-webdav/caldav"
)

// matchCalendarObject evaluates a calendar-query filter against an object after
// applying its RECURRENCE-ID overrides to the recurrence set.
//
// go-webdav expands a series with go-ical's Component.RecurrenceSet, which only
// looks at RRULE, EXDATE and RDATE. An exception (a VEVENT with RECURRENCE-ID)
// replaces one instance, but the library knows nothing about it, so an event
// moved by an override kept matching at its original slot and the object came
// back for a range where the client then shows nothing (issue #59).
//
// The correction is applied to a copy: the object returned to the client must
// keep exactly what is stored.
func matchCalendarObject(filter webdavcaldav.CompFilter, obj *webdavcaldav.CalendarObject) (bool, error) {
	if !hasOverrides(obj.Data.Component) {
		return matchFilter(filter, obj)
	}
	clone, err := cloneCalendar(obj.Data)
	if err != nil {
		// Never drop the object because its copy could not be built: match it
		// with the local matcher's rules, as before.
		return matchFilter(filter, obj)
	}
	applyOverridesToRule(clone.Component)

	shallow := *obj
	shallow.Data = clone
	return matchFilter(filter, &shallow)
}

// hasOverrides reports whether the object carries exceptions.
func hasOverrides(comp *ical.Component) bool {
	for _, child := range comp.Children {
		if mayRecur(child) && child.Props.Get(ical.PropRecurrenceID) != nil {
			return true
		}
	}
	return false
}

// mayRecur reports whether the component is of a type that may be a series with
// exceptions, and not a VTIMEZONE.
func mayRecur(comp *ical.Component) bool {
	switch comp.Name {
	case ical.CompEvent, ical.CompToDo, ical.CompJournal:
		return true
	}
	return false
}

// cloneCalendar encodes and decodes the object. The parsed component does not
// keep its source bytes, and the encoding round trip is the simplest way to get
// an independent copy.
func cloneCalendar(cal *ical.Calendar) (*ical.Calendar, error) {
	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, err
	}
	return ical.NewDecoder(&buf).Decode()
}

// applyOverridesToRule folds the exceptions into the master's recurrence set:
// the overridden slot stops being an instance (EXDATE) and the override's own
// start becomes one (RDATE). An exception without DTSTART (a cancelled
// instance) only removes its slot.
//
// The values are copied verbatim, so a DATE stays a DATE and a TZID keeps its
// zone; go-ical resolves the zone when it expands the rule.
func applyOverridesToRule(comp *ical.Component) {
	var master *ical.Component
	var overrides []*ical.Component
	for _, child := range comp.Children {
		if !mayRecur(child) {
			continue
		}
		if child.Props.Get(ical.PropRecurrenceID) != nil {
			overrides = append(overrides, child)
			continue
		}
		if master == nil {
			master = child
		}
	}
	if master == nil || len(overrides) == 0 {
		return
	}
	uid, _ := master.Props.Text(ical.PropUID)

	for _, override := range overrides {
		if overrideUID, _ := override.Props.Text(ical.PropUID); uid != "" && overrideUID != uid {
			continue
		}
		rid := override.Props.Get(ical.PropRecurrenceID)
		if rid == nil {
			continue
		}
		addTimeProp(master, ical.PropExceptionDates, *rid)
		if start := override.Props.Get(ical.PropDateTimeStart); start != nil {
			addTimeProp(master, ical.PropRecurrenceDates, *start)
		}
	}
}

// addTimeProp copies a date or date-time property under another name, keeping
// its value type and zone. RANGE=THISANDFUTURE only applies to RECURRENCE-ID
// and would be meaningless on EXDATE or RDATE.
func addTimeProp(to *ical.Component, name string, from ical.Prop) {
	prop := ical.NewProp(name)
	prop.Value = from.Value
	for key, values := range from.Params {
		prop.Params[key] = append([]string(nil), values...)
	}
	prop.Params.Del(ical.ParamRange)
	to.Props.Add(prop)
}
