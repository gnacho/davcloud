import { describe, expect, it } from "vitest";
import { buildEventICS, editEventICS, expandICS, type EventDraft } from "./ics";

const meta = { url: "http://dav/e1.ics", etag: '"x"' };

function weeklyMaster(): string {
  return [
    "BEGIN:VCALENDAR",
    "VERSION:2.0",
    "PRODID:-//davcloud//test//EN",
    "BEGIN:VEVENT",
    "UID:semanal",
    "DTSTAMP:20250101T000000Z",
    "DTSTART:20250106T090000Z",
    "DTEND:20250106T100000Z",
    "RRULE:FREQ=WEEKLY",
    "SUMMARY:Reunion semanal",
    "END:VEVENT",
    "END:VCALENDAR",
    "",
  ].join("\r\n");
}

describe("expandICS", () => {
  it("expands a weekly recurrence inside the range", () => {
    const evs = expandICS(weeklyMaster(), meta, new Date("2026-10-01T00:00:00Z"), new Date("2026-10-31T23:59:59Z"));
    expect(evs.length).toBeGreaterThanOrEqual(4);
    for (const ev of evs) {
      expect(ev.recurring).toBe(true);
      expect(ev.title).toBe("Reunion semanal");
      expect(ev.start.getUTCDay()).toBe(1); // Monday: DTSTART 2025-01-06 was a Monday
    }
  });

  it("drops a non-recurring event outside the range", () => {
    const ics = buildEventICS({ uid: "p1", title: "Fuera", start: new Date("2026-01-02T10:00:00Z"), end: new Date("2026-01-02T11:00:00Z"), allDay: false });
    const evs = expandICS(ics, meta, new Date("2026-10-01T00:00:00Z"), new Date("2026-10-31T23:59:59Z"));
    expect(evs).toHaveLength(0);
  });

  it("keeps a non-recurring event inside the range", () => {
    const ics = buildEventICS({ uid: "p2", title: "Dentro", start: new Date("2026-10-20T10:00:00Z"), end: new Date("2026-10-20T11:00:00Z"), allDay: false });
    const evs = expandICS(ics, meta, new Date("2026-10-01T00:00:00Z"), new Date("2026-10-31T23:59:59Z"));
    expect(evs).toHaveLength(1);
    expect(evs[0].title).toBe("Dentro");
    expect(evs[0].uid).toBe("p2");
  });

  it("returns nothing for unparseable input", () => {
    expect(expandICS("esto no es ical", meta, new Date(), new Date())).toHaveLength(0);
  });
});

describe("buildEventICS", () => {
  it("produces a parseable single VEVENT with the given UID and title", () => {
    const ics = buildEventICS({ uid: "p3", title: "Con: coma", start: new Date("2026-11-01T10:00:00Z"), end: new Date("2026-11-01T11:00:00Z"), allDay: false });
    const evs = expandICS(ics, meta, new Date("2026-11-01T00:00:00Z"), new Date("2026-11-30T23:59:59Z"));
    expect(evs).toHaveLength(1);
    expect(evs[0].uid).toBe("p3");
    expect(evs[0].title).toBe("Con: coma");
  });
});

describe("buildEventICS dates", () => {
  it("writes an all-day event as dates and a timed one in UTC", () => {
    const day = buildEventICS({ title: "x", start: new Date(2026, 9, 20), end: new Date(2026, 9, 21), allDay: true });
    expect(day).toContain("DTSTART;VALUE=DATE:20261020\r\n");
    expect(day).toContain("DTEND;VALUE=DATE:20261021\r\n");
    const at = new Date("2026-10-20T10:00:00Z");
    expect(buildEventICS({ title: "x", start: at, end: at, allDay: false })).toContain("DTSTART:20261020T100000Z\r\n");
  });
});

describe("editEventICS", () => {
  const event = (...extra: string[]) =>
    ["BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:x", "BEGIN:VEVENT", "UID:u", "DTSTAMP:20260101T000000Z", ...extra,
      "SUMMARY:Cita", "LOCATION:Sala 1", "ATTENDEE;CN=Ana;PARTSTAT=ACCEPTED:mailto:ana@example.com", "X-OTHER;A=b:c",
      "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "DESCRIPTION:x", "END:VALARM", "END:VEVENT", "END:VCALENDAR", ""].join("\r\n");
  const madrid = event("DTSTART;TZID=Europe/Madrid:20260703T090000", "DURATION:PT1H");
  const edit = (raw: string, change: Partial<EventDraft>) => {
    const [ev] = expandICS(raw, meta, new Date("2026-01-01T00:00:00Z"), new Date("2026-12-31T00:00:00Z"));
    return editEventICS(raw, { ...ev, ...change });
  };
  const rest = ["LOCATION:Sala 1", "mailto:ana@example.com", "PARTSTAT=ACCEPTED", "X-OTHER;A=b:c", "TRIGGER:-PT15M"];

  it("changes the title and keeps everything else, the time included", () => {
    const out = edit(madrid, { title: "Otra" });
    for (const s of [...rest, "SUMMARY:Otra", "DTSTART;TZID=Europe/Madrid:20260703T090000", "DURATION:PT1H"]) expect(out).toContain(s);
    expect(out).not.toContain("SEQUENCE");
  });

  it("moves an event in its own zone", () => {
    const out = edit(madrid, { start: new Date("2026-12-03T09:00:00Z"), end: new Date("2026-12-03T10:30:00Z") });
    for (const s of [...rest, "DTSTART;TZID=Europe/Madrid:20261203T100000\r\n", "DTEND;TZID=Europe/Madrid:20261203T113000\r\n", "SEQUENCE:1"]) expect(out).toContain(s);
    expect(out).not.toContain("DURATION");
    expect(out.match(/DTSTART/g)).toHaveLength(1);
  });

  it("keeps UTC, floating and all-day events as they are", () => {
    const start = new Date(2026, 9, 20, 10), end = new Date(2026, 9, 20, 11);
    const z = start.toISOString().replace(/[-:]|\.\d+/g, "");
    expect(edit(event("DTSTART:20260703T090000Z"), { start, end })).toContain(`DTSTART:${z}\r\n`);
    expect(edit(event("DTSTART:20260703T090000"), { start, end })).toContain("DTSTART:20261020T100000\r\n");
    expect(edit(event("DTSTART;VALUE=DATE:20260703"), { start, end: new Date(2026, 9, 22) })).toContain("DTEND;VALUE=DATE:20261022\r\n");
  });

  it("refuses a series", () => {
    expect(() => edit(weeklyMaster(), { title: "x" })).toThrow();
  });
});

describe("expandICS with overrides", () => {
  it("draws a moved occurrence once, with its own title", () => {
    const moved = weeklyMaster().replace("END:VEVENT\r\n", [
      "END:VEVENT", "BEGIN:VEVENT", "UID:semanal", "DTSTAMP:20250101T000000Z", "RECURRENCE-ID:20261012T090000Z",
      "DTSTART:20261013T120000Z", "DTEND:20261013T130000Z", "SUMMARY:Movida", "END:VEVENT", ""].join("\r\n"));
    const evs = expandICS(moved, meta, new Date("2026-10-11T00:00:00Z"), new Date("2026-10-17T00:00:00Z"));
    expect(evs.map((e) => [e.title, e.start.toISOString()])).toEqual([["Movida", "2026-10-13T12:00:00.000Z"]]);
  });
});
