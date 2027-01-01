import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import icsVectors from "../../../testdata/ics-vectors.json";
import recurrenceVectors from "../../../testdata/recurrence-vectors.json";
import vcardVectors from "../../../testdata/vcard-vectors.json";
import { expandICS } from "./ics";
import { parseVCard } from "./vcard";

// The server reads the same files; see testdata/README.md.

const join = (lines: string[]) => lines.join("\r\n") + "\r\n";
// The known differences of the UI, none today. See testdata/README.md.
const known = <T,>(v: unknown, right: T): T => (v as { web?: { expected: T } }).web?.expected ?? right;

const meta = { url: "/x", etag: "" };

// "20260105T093000Z" to a Date.
const at = (s: string) =>
  new Date(s.replace(/(\d{4})(\d\d)(\d\d)T(\d\d)(\d\d)(\d\d)Z/, "$1-$2-$3T$4:$5:$6Z"));

// The UI draws all-day events in the zone of the browser.
beforeAll(() => void vi.stubEnv("TZ", "UTC"));
afterAll(() => void vi.unstubAllEnvs());

describe("ics vectors", () => {
  for (const v of icsVectors) {
    if (!v.expected) continue;
    it(v.name, () => {
      const [ev] = expandICS(join(v.ics), meta, at("20260101T000000Z"), at("20260201T000000Z"));
      expect({ uid: ev.uid, title: ev.title }).toEqual({
        uid: v.expected.uid,
        title: v.expected.title || "(sin título)",
      });
    });
  }
});

describe("vcard vectors", () => {
  for (const v of vcardVectors) {
    if (!v.expected) continue;
    it(v.name, () => {
      const c = parseVCard(join(v.vcard), "", "");
      const got = { uid: c.uid, fn: c.fn, email: c.email ?? "", tel: c.tel ?? "", note: c.note ?? "" };
      expect(got).toEqual(known(v, v.expected));
    });
  }
});

describe("recurrence vectors", () => {
  for (const v of recurrenceVectors) {
    it(v.name, () => {
      const got = v.windows.map(({ start, end }) =>
        expandICS(join(v.ics), meta, at(start), at(end)).some((e) => e.start < at(end) && e.end > at(start))
      );
      expect(got).toEqual(known(v, v.windows.map((w) => w.expected)));
    });
  }
});
