package caldav

// This file is derived from go-webdav's caldav/match.go (MIT, Copyright (c)
// 2020 Simon Ser), with one deliberate change: matchCompTimeRange for
// recurring components.
//
// The upstream matcher answers a component time-range by looking only at
// instance *starts*: rset.Between returns the start of each occurrence, never
// its body. Two consequences (issue #63):
//
//  1. An instance that begins before the range but overlaps it with its body
//     is never matched, while the exact same event stored without an RRULE is
//     (the single-event branch checks the end).
//  2. A time-range with a start but no end hands the zero time.Time to
//     rset.Between, which returns nothing, so every recurring master is
//     dropped. A freshly created client account (which queries a window by
//     start only) sees a calendar with no recurring series at all.
//
// matchRecurringTimeRange reimplements that branch to honour both cases, while
// keeping the single-event semantics verbatim in instanceOverlaps.

import (
	"strings"
	"time"

	"github.com/emersion/go-ical"
	webdavcaldav "github.com/emersion/go-webdav/caldav"
	"github.com/teambition/rrule-go"
)

// matchFilter reports whether the calendar object matches the query filter.
// It is the local replacement for webdavcaldav.Match.
func matchFilter(query webdavcaldav.CompFilter, co *webdavcaldav.CalendarObject) (bool, error) {
	if co.Data == nil || co.Data.Component == nil {
		panic("request to process empty calendar object")
	}
	return match(query, co.Data.Component)
}

func match(filter webdavcaldav.CompFilter, comp *ical.Component) (bool, error) {
	if comp.Name != filter.Name {
		return filter.IsNotDefined, nil
	}

	var zeroDate time.Time
	if filter.Start != zeroDate {
		match, err := matchCompTimeRange(filter.Start, filter.End, comp)
		if err != nil {
			return false, err
		}
		if !match {
			return false, nil
		}
	}
	for _, compFilter := range filter.Comps {
		match, err := matchCompFilter(compFilter, comp)
		if err != nil {
			return false, err
		}
		if !match {
			return false, nil
		}
	}
	for _, propFilter := range filter.Props {
		match, err := matchPropFilter(propFilter, comp)
		if err != nil {
			return false, err
		}
		if !match {
			return false, nil
		}
	}
	return true, nil
}

func matchCompFilter(filter webdavcaldav.CompFilter, comp *ical.Component) (bool, error) {
	var matches []*ical.Component

	for _, child := range comp.Children {
		match, err := match(filter, child)
		if err != nil {
			return false, err
		} else if match {
			matches = append(matches, child)
		}
	}
	if len(matches) == 0 {
		return filter.IsNotDefined, nil
	}
	return true, nil
}

func matchPropFilter(filter webdavcaldav.PropFilter, comp *ical.Component) (bool, error) {
	// TODO: this only matches first field, there can be multiple
	field := comp.Props.Get(filter.Name)
	if field == nil {
		return filter.IsNotDefined, nil
	}

	for _, paramFilter := range filter.ParamFilter {
		if !matchParamFilter(paramFilter, field) {
			return false, nil
		}
	}

	var zeroDate time.Time
	if filter.Start != zeroDate {
		match, err := matchPropTimeRange(filter.Start, filter.End, field)
		if err != nil {
			return false, err
		}
		if !match {
			return false, nil
		}
	} else if filter.TextMatch != nil {
		if !matchTextMatch(*filter.TextMatch, field.Value) {
			return false, nil
		}
		return true, nil
	}
	// empty prop-filter, property exists
	return true, nil
}

func matchCompTimeRange(start, end time.Time, comp *ical.Component) (bool, error) {
	// See https://datatracker.ietf.org/doc/html/rfc4791#section-9.9

	// evaluate recurring components
	rset, err := comp.RecurrenceSet(start.Location())
	if err != nil {
		return false, err
	}
	if rset != nil {
		return matchRecurringTimeRange(start, end, rset, comp, start.Location()), nil
	}

	// TODO handle more than just events
	if comp.Name != ical.CompEvent {
		return false, nil
	}
	event := ical.Event{Component: comp}

	eventStart, err := event.DateTimeStart(start.Location())
	if err != nil {
		return false, err
	}
	eventEnd, err := event.DateTimeEnd(end.Location())
	if err != nil {
		return false, err
	}

	return instanceOverlaps(start, end, eventStart, eventEnd), nil
}

// matchRecurringTimeRange reports whether any instance of the recurrence set
// overlaps [start, end). A missing end is unbounded: the object matches if any
// instance starts at or after start, or reaches past start, which rset.After
// answers in one step without walking the whole (possibly infinite) set.
func matchRecurringTimeRange(start, end time.Time, rset *rrule.Set, comp *ical.Component, loc *time.Location) bool {
	dur := instanceDuration(comp, loc)

	if end.IsZero() {
		return !rset.After(start.Add(-dur), false).IsZero()
	}

	// The library matched on instance starts only (rset.Between returns start
	// times, inclusive on both ends). Widen the expansion window by dur on the
	// left so an instance that began before start but overlaps it is seen, and
	// compare each instance's body rather than only its start.
	for _, inst := range rset.Between(start.Add(-dur), end, true) {
		instEnd := inst.Add(dur)
		if !inst.After(end) && instEnd.After(start) {
			return true
		}
	}
	return false
}

// instanceDuration returns the length of one occurrence of the component, or
// zero when it carries no duration (a point-in-time event, or a broken one).
func instanceDuration(comp *ical.Component, loc *time.Location) time.Duration {
	event := ical.Event{Component: comp}
	eventStart, err := event.DateTimeStart(loc)
	if err != nil {
		return 0
	}
	eventEnd, err := event.DateTimeEnd(loc)
	if err != nil {
		return 0
	}
	if eventEnd.Before(eventStart) {
		return 0
	}
	return eventEnd.Sub(eventStart)
}

// instanceOverlaps reports whether a single instance [eventStart, eventEnd)
// overlaps the requested [start, end) range, following go-webdav's semantics:
// the instance matches when it starts inside, ends inside, or covers the range.
// A zero end means an unbounded range.
func instanceOverlaps(start, end, eventStart, eventEnd time.Time) bool {
	// Instance starts in time range
	if eventStart.After(start) && (end.IsZero() || eventStart.Before(end)) {
		return true
	}
	// Instance ends in time range
	if eventEnd.After(start) && (end.IsZero() || eventEnd.Before(end)) {
		return true
	}
	// Instance covers entire time range plus some
	if eventStart.Before(start) && (!end.IsZero() && eventEnd.After(end)) {
		return true
	}
	return false
}

func matchPropTimeRange(start, end time.Time, field *ical.Prop) (bool, error) {
	// See https://datatracker.ietf.org/doc/html/rfc4791#section-9.9

	ptime, err := field.DateTime(start.Location())
	if err != nil {
		return false, err
	}
	if ptime.After(start) && (end.IsZero() || ptime.Before(end)) {
		return true, nil
	}
	return false, nil
}

func matchParamFilter(filter webdavcaldav.ParamFilter, field *ical.Prop) bool {
	// TODO there can be multiple values
	value := field.Params.Get(filter.Name)
	if value == "" {
		return filter.IsNotDefined
	} else if filter.IsNotDefined {
		return false
	}
	if filter.TextMatch != nil {
		return matchTextMatch(*filter.TextMatch, value)
	}
	return true
}

func matchTextMatch(txt webdavcaldav.TextMatch, value string) bool {
	// TODO: handle text-match collation attribute
	match := strings.Contains(value, txt.Text)
	if txt.NegateCondition {
		match = !match
	}
	return match
}
