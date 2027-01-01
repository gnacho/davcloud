package caldav

// This file is derived from go-webdav's caldav/match.go (MIT, Copyright (c)
// 2020 Simon Ser), with one deliberate change: how a component is
// matched against a time range.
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
// matchRecurringTimeRange reimplements that branch to honour both cases.
// recurrenceSet and instanceOverlaps replace two more upstream pieces, which
// miss lists of dates and ranges that share an edge with the event.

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
	// The component is there, so a filter asking for its absence cannot match
	// (RFC 4791 9.7.1). Reachable for the top-level VCALENDAR filter; nested
	// ones are answered in matchCompFilter.
	if filter.IsNotDefined {
		return false, nil
	}

	if !filter.Start.IsZero() || !filter.End.IsZero() {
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
	// A filter asking for the component's absence is answered by name alone:
	// delegating to match would ask every child "do you not exist?", and a
	// child of some other name would answer yes.
	if filter.IsNotDefined {
		for _, child := range comp.Children {
			if child.Name == filter.Name {
				return false, nil
			}
		}
		return true, nil
	}

	for _, child := range comp.Children {
		match, err := match(filter, child)
		if err != nil {
			return false, err
		}
		if match {
			return true, nil
		}
	}
	return false, nil
}

// matchPropFilter reports whether a property filter matches the component.
//
// A property may legitimately appear several times - ATTENDEE, CATEGORIES,
// COMMENT, RELATED-TO, RESOURCES - and Props.Get returns only the first, so
// every instance is tested and one match is enough. Filtering by ATTENDEE used
// to see the first guest and nobody else.
func matchPropFilter(filter webdavcaldav.PropFilter, comp *ical.Component) (bool, error) {
	fields := comp.Props.Values(filter.Name)
	if len(fields) == 0 {
		return filter.IsNotDefined, nil
	}
	// The property is there, so a filter asking for its absence cannot match
	// (RFC 4791 9.7.2). matchParamFilter already answers its own level this
	// way; this level used to fall through to "property exists" and report a
	// match instead.
	if filter.IsNotDefined {
		return false, nil
	}

	for i := range fields {
		match, err := matchPropInstance(filter, &fields[i])
		if err != nil {
			return false, err
		}
		if match {
			return true, nil
		}
	}
	return false, nil
}

// matchPropInstance applies a property filter to one instance of the property.
func matchPropInstance(filter webdavcaldav.PropFilter, field *ical.Prop) (bool, error) {
	for _, paramFilter := range filter.ParamFilter {
		if !matchParamFilter(paramFilter, field) {
			return false, nil
		}
	}

	if !filter.Start.IsZero() || !filter.End.IsZero() {
		return matchPropTimeRange(filter.Start, filter.End, field)
	}
	if filter.TextMatch != nil {
		return matchTextMatch(*filter.TextMatch, field.Value), nil
	}
	// empty prop-filter, property exists
	return true, nil
}

// matchCompTimeRange reports whether the component overlaps the time range, as
// RFC 4791 section 9.9 defines it for each type of component. A zero start or
// end leaves that side open.
func matchCompTimeRange(start, end time.Time, comp *ical.Component) (bool, error) {
	switch comp.Name {
	case ical.CompEvent, ical.CompToDo, ical.CompJournal:
	case ical.CompAlarm:
		// Its triggers hang from the parent component, which is not at hand
		// here. A client discards an object it did not need, but it cannot
		// know about one that was left out.
		return true, nil
	default:
		return false, nil
	}

	loc := time.UTC
	rset, err := recurrenceSet(comp, loc)
	if err != nil {
		return false, err
	}
	if rset != nil {
		return matchRecurringTimeRange(start, end, rset, comp, loc), nil
	}
	if comp.Name == ical.CompToDo {
		return matchToDoTimeRange(start, end, comp, loc)
	}

	first, last, err := instanceBounds(comp, loc)
	if err != nil {
		return false, err
	}
	if first.IsZero() {
		return false, nil // a journal without DTSTART never overlaps
	}
	return instanceOverlaps(start, end, first, last), nil
}

// matchToDoTimeRange is the VTODO table of RFC 4791 section 9.9. A task may
// have no dates at all, and then it overlaps any range.
func matchToDoTimeRange(start, end time.Time, comp *ical.Component, loc *time.Location) (bool, error) {
	times := map[string]time.Time{}
	for _, name := range []string{ical.PropDateTimeStart, ical.PropDue, ical.PropCompleted, ical.PropCreated} {
		t, err := comp.Props.DateTime(name, loc)
		if err != nil {
			return false, err
		}
		times[name] = t
	}
	dtstart, due := times[ical.PropDateTimeStart], times[ical.PropDue]
	completed, created := times[ical.PropCompleted], times[ical.PropCreated]
	// until and from answer "the range ends at or after t" and "the range
	// starts at or before t", with an open side always true.
	until := func(t time.Time) bool { return end.IsZero() || !end.Before(t) }
	from := func(t time.Time) bool { return !start.After(t) }

	switch {
	case !dtstart.IsZero():
		_, last, err := instanceBounds(comp, loc)
		if err != nil {
			return false, err
		}
		return instanceOverlaps(start, end, dtstart, last), nil
	case !due.IsZero():
		return start.Before(due) && until(due), nil
	case !completed.IsZero() && !created.IsZero():
		return (from(created) || from(completed)) && (until(created) || until(completed)), nil
	case !completed.IsZero():
		return from(completed) && until(completed), nil
	case !created.IsZero():
		return end.IsZero() || end.After(created), nil
	}
	return true, nil
}

// matchRecurringTimeRange reports whether any instance of the recurrence set
// overlaps [start, end). A missing end is unbounded: the object matches if any
// instance starts at or after start, or reaches past start, which rset.After
// answers in one step without walking the whole (possibly infinite) set.
func matchRecurringTimeRange(start, end time.Time, rset *rrule.Set, comp *ical.Component, loc *time.Location) bool {
	dur := instanceDuration(comp, loc)

	if end.IsZero() {
		// Without a length, an instance exactly at start counts.
		return !rset.After(start.Add(-dur), dur == 0).IsZero()
	}

	// The library matched on instance starts only (rset.Between returns start
	// times, inclusive on both ends). Widen the expansion window by dur on the
	// left so an instance that began before start but overlaps it is seen, and
	// compare each instance's body rather than only its start.
	for _, inst := range rset.Between(start.Add(-dur), end, true) {
		if instanceOverlaps(start, end, inst, inst.Add(dur)) {
			return true
		}
	}
	return false
}

// RecurrenceSet returns the instances of a component (nil if it does not recur)
// and the length of each. It is what calendar-query matches against, exported
// so the free-busy report counts the same instances.
func RecurrenceSet(comp *ical.Component, loc *time.Location) (*rrule.Set, time.Duration, error) {
	rset, err := recurrenceSet(comp, loc)
	return rset, instanceDuration(comp, loc), err
}

// recurrenceSet is go-ical's Component.RecurrenceSet with the two cases it does
// not cover: RDATE and EXDATE hold a list of values (RFC 5545 3.8.5), which it
// fails to parse, and RDATE may come without RRULE, which it ignores. It
// returns nil for a component that does not recur.
func recurrenceSet(comp *ical.Component, loc *time.Location) (*rrule.Set, error) {
	option, err := comp.Props.RecurrenceRule()
	if err != nil {
		return nil, err
	}
	exdates, err := dateList(comp, ical.PropExceptionDates, loc)
	if err != nil {
		return nil, err
	}
	rdates, err := dateList(comp, ical.PropRecurrenceDates, loc)
	if err != nil {
		return nil, err
	}
	if option == nil && len(rdates) == 0 && len(exdates) == 0 {
		return nil, nil
	}
	// Tasks may repeat on their due date, without DTSTART.
	start, _, err := instanceBounds(comp, loc)
	if err != nil {
		return nil, err
	}
	if start.IsZero() {
		return nil, nil // nothing to repeat from; the library would use today
	}

	set := &rrule.Set{}
	if option != nil {
		rule, err := rrule.NewRRule(*option)
		if err != nil {
			return nil, err
		}
		set.RRule(rule)
	} else {
		// DTSTART is the first instance, and here no rule generates it.
		rdates = append(rdates, start)
	}
	set.DTStart(start)
	set.SetRDates(rdates)
	set.SetExDates(exdates)
	return set, nil
}

// dateList parses every value of every property called name. Of a PERIOD only
// the start is used: its instance gets the length of the event.
func dateList(comp *ical.Component, name string, loc *time.Location) ([]time.Time, error) {
	var out []time.Time
	for _, prop := range comp.Props.Values(name) {
		period := prop.ValueType() == ical.ValuePeriod
		for _, value := range strings.Split(prop.Value, ",") {
			one := ical.Prop{Name: name, Params: prop.Params, Value: strings.TrimSpace(value)}
			if period {
				one.Value, _, _ = strings.Cut(one.Value, "/")
				one.Params = ical.Params{}
				if tzid := prop.Params.Get(ical.ParamTimezoneID); tzid != "" {
					one.Params.Set(ical.ParamTimezoneID, tzid)
				}
			}
			t, err := one.DateTime(loc)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// instanceBounds returns the start and end of the component as written, that is,
// of its first occurrence when it recurs. The end is DTEND or DUE, or comes from
// DURATION; without any of them a whole-day event or journal lasts that day and
// the rest have no length. A task may have a due date only, which then is its
// start too. Both are zero when there are no dates.
func instanceBounds(comp *ical.Component, loc *time.Location) (start, end time.Time, err error) {
	if start, err = comp.Props.DateTime(ical.PropDateTimeStart, loc); err != nil {
		return start, end, err
	}
	endProp := ical.PropDateTimeEnd
	if comp.Name == ical.CompToDo {
		endProp = ical.PropDue
	}
	if end, err = comp.Props.DateTime(endProp, loc); err != nil {
		return start, end, err
	}
	if start.IsZero() {
		start = end
	}
	if end.IsZero() {
		end = start
		if p := comp.Props.Get(ical.PropDuration); p != nil {
			dur, err := p.Duration()
			if err != nil {
				return start, end, err
			}
			end = start.Add(dur)
		} else if p := comp.Props.Get(ical.PropDateTimeStart); p != nil && p.ValueType() == ical.ValueDate && comp.Name != ical.CompToDo {
			end = start.AddDate(0, 0, 1)
		}
	}
	return start, end, nil
}

// instanceDuration returns the length of one occurrence of the component, or
// zero when it carries no duration (a point-in-time event, or a broken one).
func instanceDuration(comp *ical.Component, loc *time.Location) time.Duration {
	start, end, err := instanceBounds(comp, loc)
	if err != nil || end.Before(start) {
		return 0
	}
	return end.Sub(start)
}

// instanceOverlaps reports whether the instance [eventStart, eventEnd) overlaps
// the requested [start, end), as RFC 4791 9.9 defines it: touching edges do not
// count, and an instance without length matches when it is inside the range. A
// zero end means an unbounded range.
func instanceOverlaps(start, end, eventStart, eventEnd time.Time) bool {
	if !end.IsZero() && !eventStart.Before(end) {
		return false
	}
	if !eventEnd.After(eventStart) {
		return !eventStart.Before(start)
	}
	return eventEnd.After(start)
}

func matchPropTimeRange(start, end time.Time, field *ical.Prop) (bool, error) {
	// See https://datatracker.ietf.org/doc/html/rfc4791#section-9.9

	ptime, err := field.DateTime(time.UTC)
	if err != nil {
		return false, err
	}
	return !ptime.Before(start) && (end.IsZero() || ptime.Before(end)), nil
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

// matchTextMatch reports whether value satisfies a text-match.
//
// RFC 4791 9.7.5 gives collation a default of i;ascii-casemap - "the default
// used if this attribute is not specified" - so the comparison folds ASCII
// case. The attribute itself cannot be honoured here: go-webdav v0.7.0 parses
// it and then drops it in decodePropFilter, so the backend only ever receives
// the text (issue #67). Implementing the default is therefore both correct for
// every request that omits the attribute and all that can be done locally.
//
// NegateCondition is lost in those same three lines and is always false. The
// branch stays so that fixing the decode needs no change here.
func matchTextMatch(txt webdavcaldav.TextMatch, value string) bool {
	match := strings.Contains(asciiFold(value), asciiFold(txt.Text))
	if txt.NegateCondition {
		match = !match
	}
	return match
}

// asciiFold lowercases A-Z and leaves every other byte alone, which is what
// i;ascii-casemap does. strings.ToLower would fold non-ASCII letters too,
// which is i;unicode-casemap: a different collation, and not the default.
// Bytes of a multi-byte UTF-8 sequence are all >= 0x80, so they are untouched.
func asciiFold(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
