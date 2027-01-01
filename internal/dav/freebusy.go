package dav

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	"davcloud/internal/auth"
	caldavbe "davcloud/internal/caldav"
)

// free-busy-query (RFC 4791, section 7.10). It was advertised in
// supported-report-set, but go-webdav v0.7 does not implement it, so the
// REPORT answered 400. Scheduling-aware clients (Thunderbird, iOS) use it to
// show when the user is busy.

type freeBusyBody struct {
	TimeRange struct {
		Start string `xml:"start,attr"`
		End   string `xml:"end,attr"`
	} `xml:"urn:ietf:params:xml:ns:caldav time-range"`
}

type busyPeriod struct {
	start, end time.Time
	fbtype     string // BUSY or BUSY-TENTATIVE
}

const icalUTC = "20060102T150405Z"

// handleFreeBusy answers a free-busy-query on a calendar collection with a
// VFREEBUSY of the busy time inside the requested range. Events marked
// TRANSP:TRANSPARENT or STATUS:CANCELLED do not count, STATUS:TENTATIVE ones
// are BUSY-TENTATIVE, recurrences are expanded (under the same budget as
// calendar-query) and RECURRENCE-ID overrides replace the instances they
// stand for.
func (h *Handler) handleFreeBusy(w http.ResponseWriter, r *http.Request, raw []byte) error {
	if user := auth.User(r.Context()); user != "" {
		if _, err := h.collections(user); err != nil {
			return err
		}
	}
	res, err := h.resolve(r)
	if err != nil {
		return err
	}
	if res.coll == "" || res.item != "" {
		return &davError{code: http.StatusForbidden, msg: "dav: free-busy-query applies to a calendar collection"}
	}
	var body freeBusyBody
	if err := xml.Unmarshal(raw, &body); err != nil {
		return &davError{code: http.StatusBadRequest, msg: "dav: malformed free-busy-query body"}
	}
	start, err1 := time.Parse(icalUTC, body.TimeRange.Start)
	end, err2 := time.Parse(icalUTC, body.TimeRange.End)
	if err1 != nil || err2 != nil || !end.After(start) {
		return &davError{code: http.StatusBadRequest, msg: "dav: free-busy-query needs a time-range with UTC start and end"}
	}

	names, err := h.Store.ListItems(res.user, res.coll)
	if err != nil {
		return &davError{code: http.StatusInternalServerError, msg: "dav: cannot list the collection"}
	}
	var periods []busyPeriod
	for _, n := range names {
		if err := r.Context().Err(); err != nil {
			return err
		}
		data, err := h.Store.ReadItem(res.user, res.coll, n)
		if err != nil {
			continue
		}
		cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
		if err != nil {
			continue
		}
		periods = append(periods, h.busyPeriods(cal.Component, start, end)...)
	}

	var sb strings.Builder
	sb.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//davcloud//free-busy//EN\r\n")
	sb.WriteString("BEGIN:VFREEBUSY\r\n")
	sb.WriteString("DTSTAMP:" + time.Now().UTC().Format(icalUTC) + "\r\n")
	sb.WriteString("DTSTART:" + start.Format(icalUTC) + "\r\n")
	sb.WriteString("DTEND:" + end.Format(icalUTC) + "\r\n")
	for _, p := range mergePeriods(periods) {
		fmt.Fprintf(&sb, "FREEBUSY;FBTYPE=%s:%s/%s\r\n", p.fbtype, p.start.Format(icalUTC), p.end.Format(icalUTC))
	}
	sb.WriteString("END:VFREEBUSY\r\nEND:VCALENDAR\r\n")

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
	return nil
}

// busyPeriods returns the busy time of the VEVENTs of one calendar object,
// clipped to [start, end).
func (h *Handler) busyPeriods(cal *ical.Component, start, end time.Time) []busyPeriod {
	expand := !caldavbe.OverInstanceBudget(cal, start, end, h.MaxExpand)
	overridden := map[int64]bool{}
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent {
			continue
		}
		if p := c.Props.Get(ical.PropRecurrenceID); p != nil {
			if t, err := p.DateTime(time.UTC); err == nil {
				overridden[t.Unix()] = true
			}
		}
	}

	var out []busyPeriod
	add := func(s, e time.Time, fbtype string) {
		if e.Before(s) || e.Equal(s) {
			e = s // zero-length events block nothing
		}
		if s.Before(start) {
			s = start
		}
		if e.After(end) {
			e = end
		}
		if e.After(s) {
			out = append(out, busyPeriod{s.UTC(), e.UTC(), fbtype})
		}
	}
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent {
			continue
		}
		if p := c.Props.Get(ical.PropTransparency); p != nil && strings.EqualFold(p.Value, "TRANSPARENT") {
			continue
		}
		fbtype := "BUSY"
		if p := c.Props.Get(ical.PropStatus); p != nil {
			switch strings.ToUpper(p.Value) {
			case "CANCELLED":
				continue
			case "TENTATIVE":
				fbtype = "BUSY-TENTATIVE"
			}
		}
		ev := ical.Event{Component: c}
		s, err := ev.DateTimeStart(time.UTC)
		if err != nil {
			continue
		}
		e, err := ev.DateTimeEnd(time.UTC)
		if err != nil || e.IsZero() {
			e = s
		}
		dur := e.Sub(s)
		isOverride := c.Props.Get(ical.PropRecurrenceID) != nil
		if !isOverride && expand {
			if rset, _, err := caldavbe.RecurrenceSet(c, time.UTC); err == nil && rset != nil {
				// Instances that start before the range can still overlap it.
				for _, is := range rset.Between(start.Add(-dur), end, true) {
					if overridden[is.Unix()] {
						continue
					}
					add(is, is.Add(dur), fbtype)
				}
				continue
			}
		}
		add(s, e, fbtype)
	}
	return out
}

// mergePeriods sorts the periods and merges overlapping ones of the same type;
// a BUSY period swallows the BUSY-TENTATIVE time it overlaps.
func mergePeriods(in []busyPeriod) []busyPeriod {
	var out []busyPeriod
	for _, fbtype := range []string{"BUSY", "BUSY-TENTATIVE"} {
		var ps []busyPeriod
		for _, p := range in {
			if p.fbtype == fbtype {
				ps = append(ps, p)
			}
		}
		sort.Slice(ps, func(i, j int) bool { return ps[i].start.Before(ps[j].start) })
		var merged []busyPeriod
		for _, p := range ps {
			if n := len(merged); n > 0 && !p.start.After(merged[n-1].end) {
				if p.end.After(merged[n-1].end) {
					merged[n-1].end = p.end
				}
				continue
			}
			merged = append(merged, p)
		}
		if fbtype == "BUSY-TENTATIVE" {
			merged = subtractBusy(merged, out)
		}
		out = append(out, merged...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].start.Before(out[j].start) })
	return out
}

// subtractBusy removes from each tentative period the parts covered by busy
// periods (both lists sorted and merged).
func subtractBusy(tentative, busy []busyPeriod) []busyPeriod {
	var out []busyPeriod
	for _, t := range tentative {
		cur := t
		for _, b := range busy {
			if !b.end.After(cur.start) || !b.start.Before(cur.end) {
				continue
			}
			if b.start.After(cur.start) {
				out = append(out, busyPeriod{cur.start, b.start, cur.fbtype})
			}
			cur.start = b.end
			if !cur.end.After(cur.start) {
				break
			}
		}
		if cur.end.After(cur.start) {
			out = append(out, cur)
		}
	}
	return out
}
