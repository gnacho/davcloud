package caldav

import (
	"context"
	"log"
	"time"

	"github.com/emersion/go-ical"
	webdavcaldav "github.com/emersion/go-webdav/caldav"
)

// maxExpandedBytes caps what the instances of one response may add up to. Every
// instance repeats the whole event, so a long description in a daily series
// would otherwise multiply into gigabytes.
const maxExpandedBytes = 32 << 20

// expansion is a CALDAV:expand element (RFC 4791, section 9.6.5): the client
// asks for the instances of a series instead of the series. go-webdav parses
// the element but does not hand it to the backend, so it travels in the context.
type expansion struct {
	start, end time.Time
	left       int64 // bytes the response may still grow by
}

type expansionKey struct{}

// WithExpansion makes the objects read under the returned context come with
// their recurrences expanded over [start, end).
func WithExpansion(ctx context.Context, start, end time.Time) context.Context {
	return context.WithValue(ctx, expansionKey{}, &expansion{start, end, maxExpandedBytes})
}

// expandObject replaces the data of obj with its instances if the request asked
// for it. An object that cannot be expanded (unknown zone, over the limits, no
// instance in the range) is left as stored: it still carries its rule, and the
// client can work out the instances by itself.
func (b *Backend) expandObject(ctx context.Context, obj *webdavcaldav.CalendarObject) {
	x, _ := ctx.Value(expansionKey{}).(*expansion)
	if x == nil {
		return
	}
	if OverInstanceBudget(obj.Data.Component, x.start, x.end, b.MaxExpandedInstances) {
		log.Printf("caldav: %s has too many instances in the requested range, sending it without expanding", obj.Path)
		return
	}
	// The stored size covers all the components, so it is an upper bound of
	// what one instance takes, give or take its RECURRENCE-ID.
	room := int(x.left / (obj.ContentLength + 64))
	out, ok, err := expandCalendar(obj.Data.Component, x.start, x.end, room)
	if err != nil || !ok {
		log.Printf("caldav: sending %s without expanding (error: %v, limit reached: %v)", obj.Path, err, !ok)
		return
	}
	if len(out.Children) == 0 {
		return
	}
	x.left -= int64(len(out.Children)) * (obj.ContentLength + 64)
	obj.Data = &ical.Calendar{Component: out}
}

// expandCalendar returns a copy of cal with one component per instance that
// overlaps [start, end), dates in UTC and no time zones or recurrence rules. It
// reports false when there would be more than limit instances. cal is not
// modified.
func expandCalendar(cal *ical.Component, start, end time.Time, limit int) (*ical.Component, bool, error) {
	type instance struct {
		uid string
		at  int64
	}
	overridden := map[instance]bool{}
	recurs := map[string]bool{}
	for _, c := range cal.Children {
		if !mayRecur(c) {
			continue
		}
		uid, _ := c.Props.Text(ical.PropUID)
		if p := c.Props.Get(ical.PropRecurrenceID); p != nil {
			at, err := p.DateTime(time.UTC)
			if err != nil {
				return nil, false, err
			}
			overridden[instance{uid, at.Unix()}] = true
			recurs[uid] = true
		}
	}

	out := &ical.Component{Name: cal.Name, Props: cal.Props}
	for _, c := range cal.Children {
		if c.Name == ical.CompTimezone {
			continue
		}
		if !mayRecur(c) {
			out.Children = append(out.Children, c)
			continue
		}
		uid, _ := c.Props.Text(ical.PropUID)
		first, last, err := instanceBounds(c, time.UTC)
		if err != nil {
			return nil, false, err
		}
		dur := instanceDuration(c, time.UTC)

		if c.Props.Get(ical.PropRecurrenceID) != nil {
			if first.IsZero() || instanceOverlaps(start, end, first, last) {
				inst, err := instanceAt(c, 0)
				if err != nil {
					return nil, false, err
				}
				out.Children = append(out.Children, inst)
			}
			continue
		}
		rset, err := recurrenceSet(c, time.UTC)
		if err != nil {
			return nil, false, err
		}
		if rset == nil {
			// Not a series: the filter already decided that it belongs here.
			inst, err := instanceAt(c, 0)
			if err != nil {
				return nil, false, err
			}
			out.Children = append(out.Children, inst)
			continue
		}
		for _, at := range rset.Between(start.Add(-dur), end, true) {
			if overridden[instance{uid, at.Unix()}] || !instanceOverlaps(start, end, at, at.Add(dur)) {
				continue
			}
			if len(out.Children) >= limit {
				return nil, false, nil
			}
			inst, err := instanceAt(c, at.Sub(first))
			if err != nil {
				return nil, false, err
			}
			rid := inst.Props.Get(ical.PropDateTimeStart)
			if rid == nil {
				rid = inst.Props.Get(ical.PropDue)
			}
			inst.Props[ical.PropRecurrenceID] = []ical.Prop{{Name: ical.PropRecurrenceID, Params: rid.Params, Value: rid.Value}}
			out.Children = append(out.Children, inst)
		}
	}
	return out, len(out.Children) <= limit, nil
}

// instanceAt copies comp moved by shift, without its recurrence properties and
// with its dates in UTC. Whole days stay as dates and floating times stay
// floating, since neither names an instant.
func instanceAt(comp *ical.Component, shift time.Duration) (*ical.Component, error) {
	out := &ical.Component{Name: comp.Name, Props: make(ical.Props, len(comp.Props)+1), Children: comp.Children}
	for name, values := range comp.Props {
		switch name {
		case ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates, "EXRULE":
			continue
		case ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropDue, ical.PropRecurrenceID:
		default:
			out.Props[name] = values
			continue
		}
		moved := make([]ical.Prop, 0, len(values))
		for _, p := range values {
			t, err := p.DateTime(time.UTC)
			if err != nil {
				return nil, err
			}
			t = t.Add(shift).UTC()
			n := ical.NewProp(name)
			switch {
			case p.ValueType() == ical.ValueDate:
				n.SetDate(t)
			case p.Params.Get(ical.ParamTimezoneID) == "" && len(p.Value) == len("20060102T150405"):
				n.Value = t.Format("20060102T150405")
			default:
				n.SetDateTime(t)
			}
			moved = append(moved, *n)
		}
		out.Props[name] = moved
	}
	return out, nil
}
