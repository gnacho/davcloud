import ICAL from "ical.js";

export interface Ev {
  key: string; // occurrence key: url + uid + start
  url: string; // DAV object url
  etag: string;
  uid: string;
  title: string;
  start: Date;
  end: Date;
  allDay: boolean;
  color?: string;
  recurring?: boolean;
  raw: string;
}

export const NO_TITLE = "(sin título)";

const DAY = 24 * 3600 * 1000;

// A rule may repeat every second. This stops the page from hanging, and still
// reaches a century of daily occurrences.
const MAX_STEPS = 50_000;

// wallClock returns the local time of a zone at an instant, written as if it
// were UTC so it can be compared and added up.
function wallClock(at: number, zone: string): number {
  const parts = new Intl.DateTimeFormat("en-US", {
    timeZone: zone,
    hourCycle: "h23",
    year: "numeric",
    month: "numeric",
    day: "numeric",
    hour: "numeric",
    minute: "numeric",
    second: "numeric",
  }).formatToParts(at);
  const n = (type: string) => Number(parts.find((p) => p.type === type)?.value);
  return Date.UTC(n("year"), n("month") - 1, n("day"), n("hour"), n("minute"), n("second"));
}

function isKnownZone(zone?: string): zone is string {
  if (!zone) return false;
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: zone });
    return true;
  } catch {
    return false;
  }
}

// toDate resolves a time to an instant. ical.js takes a TZID without its
// VTIMEZONE for a floating time, so those go through the zones of the browser.
function toDate(t: any, tzid?: string): Date {
  if (t.isDate || t.zone !== ICAL.Timezone.localTimezone || !isKnownZone(tzid)) return t.toJSDate();
  const wall = Date.UTC(t.year, t.month - 1, t.day, t.hour, t.minute, t.second);
  let at = wall - (wallClock(wall, tzid) - wall);
  at = wall - (wallClock(at, tzid) - at);
  return new Date(at);
}

const tzidOf = (prop: any): string | undefined => prop?.getParameter("tzid");

function propDate(comp: any, name: string): Date | undefined {
  const prop = comp.getFirstProperty(name);
  return prop ? toDate(prop.getFirstValue(), tzidOf(prop)) : undefined;
}

// listDates reads every value of RDATE or EXDATE. A property may hold a list.
function listDates(comp: any, name: string): Date[] {
  return comp.getAllProperties(name).flatMap((prop: any) =>
    prop.getValues().map((v: any) => toDate(v.start ?? v, tzidOf(prop)))
  );
}

// ruleDates walks the RRULEs up to the end of the range. UNTIL is compared here
// because ical.js would read it in the wrong zone when the VTIMEZONE is missing.
function ruleDates(comp: any, rangeEnd: Date): Date[] {
  const start = comp.getFirstPropertyValue("dtstart");
  const tzid = tzidOf(comp.getFirstProperty("dtstart"));
  return comp.getAllProperties("rrule").flatMap((prop: any) => {
    const out: Date[] = [];
    try {
      const rule = prop.getFirstValue().clone();
      const until = rule.until;
      rule.until = null;
      // Without this ical.js moves 29 February to 1 March in other years. They
      // have no such day, so RFC 5545 skips them.
      if (rule.freq === "YEARLY" && Object.keys(rule.parts).length === 0) {
        rule.addComponent("BYMONTH", start.month);
        rule.addComponent("BYMONTHDAY", start.day);
      }
      const it = rule.iterator(start);
      let t: any;
      for (let n = 0; n < MAX_STEPS && (t = it.next()); n++) {
        const at = toDate(t, tzid);
        if (at > rangeEnd) break;
        if (until?.isDate ? t.compareDateOnlyTz(until, ICAL.Timezone.localTimezone) > 0 : until && at > toDate(until, tzid)) break;
        out.push(at);
      }
    } catch {
      // A rule that cannot be followed: keep the dates that are certain.
    }
    return out;
  });
}

function parseCalendar(ics: string): any {
  try {
    return new ICAL.Component(ICAL.parse(ics));
  } catch {
    // ical.js refuses the whole object for one bad rule. The event still
    // happens on its first date.
    return new ICAL.Component(ICAL.parse(ics.replace(/^RRULE[;:].*(\r?\n[ \t].*)*\r?\n/gim, "")));
  }
}

const isSeries = (ics: string) => /^(RRULE|RDATE|RECURRENCE-ID)[;:]/im.test(ics);

// expandICS turns an object into the occurrences that touch the range.
export function expandICS(
  ics: string,
  meta: { url: string; etag: string },
  rangeStart: Date,
  rangeEnd: Date,
  color?: string
): Ev[] {
  try {
    const events: any[] = parseCalendar(ics).getAllSubcomponents("vevent");
    const recurring = isSeries(ics);
    // Each override replaces the occurrence it names.
    const replaced = new Set(events.map((e) => propDate(e, "recurrence-id")?.getTime()));

    return events.flatMap((comp) => {
      const start = propDate(comp, "dtstart");
      if (!start) return [];
      const allDay: boolean = comp.getFirstPropertyValue("dtstart").isDate;
      const end = propDate(comp, "dtend");
      const duration = comp.getFirstPropertyValue("duration")?.toSeconds() * 1000;
      const length = end ? end.getTime() - start.getTime() : duration || (allDay ? DAY : 0);
      // Days are counted and not added up in hours: some last 23 or 25.
      const endOf = (s: Date) =>
        allDay
          ? new Date(s.getFullYear(), s.getMonth(), s.getDate() + Math.max(1, Math.round(length / DAY)))
          : new Date(s.getTime() + length);

      let starts = [start];
      if (!comp.getFirstProperty("recurrence-id")) {
        const skip = new Set(listDates(comp, "exdate").map((d) => d.getTime()));
        const all = [start, ...listDates(comp, "rdate"), ...ruleDates(comp, rangeEnd)].map((d) => d.getTime());
        starts = [...new Set(all)].filter((t) => !skip.has(t) && !replaced.has(t)).map((t) => new Date(t));
      }

      const uid = comp.getFirstPropertyValue("uid") || meta.url;
      return starts
        .filter((s) => s <= rangeEnd && endOf(s) >= rangeStart)
        .map((s) => ({
          key: `${meta.url}#${uid}#${s.toISOString()}`,
          url: meta.url,
          etag: meta.etag,
          uid,
          title: comp.getFirstPropertyValue("summary") || NO_TITLE,
          start: s,
          end: endOf(s),
          allDay,
          color,
          recurring,
          raw: ics,
        }));
    });
  } catch {
    return [];
  }
}

export interface EventDraft {
  uid?: string;
  title: string;
  start: Date;
  end: Date;
  allDay: boolean;
}

const utc = (d: Date) => ICAL.Time.fromJSDate(d, true);

function dateOnly(d: Date): any {
  return new ICAL.Time({ year: d.getFullYear(), month: d.getMonth() + 1, day: d.getDate(), isDate: true }, ICAL.Timezone.localTimezone);
}

function setProp(comp: any, name: string, value: any) {
  const prop = comp.getFirstProperty(name);
  if (prop) prop.setValue(value);
  else comp.addPropertyWithValue(name, value);
}

// buildEventICS writes a new event. To change one that exists use editEventICS.
export function buildEventICS(d: EventDraft): string {
  const cal = new ICAL.Component(["vcalendar", [], []]);
  cal.addPropertyWithValue("prodid", "-//davcloud//ES");
  cal.addPropertyWithValue("version", "2.0");
  const ve = new ICAL.Component("vevent");
  const time = d.allDay ? dateOnly : utc;
  ve.addPropertyWithValue("uid", d.uid ?? crypto.randomUUID());
  ve.addPropertyWithValue("dtstamp", utc(new Date()));
  ve.addPropertyWithValue("dtstart", time(d.start));
  ve.addPropertyWithValue("dtend", time(d.end));
  if (d.title) ve.addPropertyWithValue("summary", d.title);
  cal.addSubcomponent(ve);
  return cal.toString();
}

// editEventICS applies the draft to a stored event and keeps everything else:
// alarms, attendees, place, description. It refuses a series, because the form
// cannot say which occurrences the change is for.
export function editEventICS(raw: string, d: EventDraft): string {
  const cal = parseCalendar(raw);
  const events = cal.getAllSubcomponents("vevent");
  if (isSeries(raw) || events.length !== 1) throw new Error("recurring events cannot be edited here");
  const ve = events[0];
  const [before] = expandICS(raw, { url: "", etag: "" }, new Date(-DAY), new Date(8.64e15));
  if (!before) throw new Error("the event cannot be read");

  const title = d.title.trim();
  if (title !== (ve.getFirstPropertyValue("summary") ?? "").trim()) {
    if (title) setProp(ve, "summary", title);
    else ve.removeAllProperties("summary");
  }

  if (+d.start !== +before.start || +d.end !== +before.end) {
    const old = ve.getFirstProperty("dtstart");
    const write = (name: string, at: Date) => {
      ve.removeAllProperties(name);
      const prop = new ICAL.Property(name, ve);
      if (d.allDay) {
        prop.setValue(dateOnly(at));
      } else {
        // Keep the zone of the event, so it still reads 9:00 where it happens.
        const tzid = tzidOf(old);
        const zone = old.getFirstValue().zone;
        if (isKnownZone(tzid)) {
          const t = ICAL.Time.fromJSDate(new Date(wallClock(+at, tzid)), true);
          t.zone = ICAL.Timezone.localTimezone;
          prop.setValue(t);
          prop.setParameter("tzid", tzid);
        } else if (zone === ICAL.Timezone.localTimezone && !tzid) {
          prop.setValue(ICAL.Time.fromJSDate(at, false));
        } else {
          prop.setValue(utc(at));
        }
      }
      ve.addProperty(prop);
    };
    write("dtstart", d.start);
    write("dtend", d.end);
    ve.removeAllProperties("duration");
    setProp(ve, "sequence", (Number(ve.getFirstPropertyValue("sequence")) || 0) + 1);
  }
  setProp(ve, "dtstamp", utc(new Date()));
  if (ve.getFirstProperty("last-modified")) setProp(ve, "last-modified", utc(new Date()));
  return cal.toString();
}
