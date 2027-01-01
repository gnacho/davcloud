import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// tsdav keeps its own reference to fetch when it is imported, so the fake one
// has to be in place before that.
const fake = vi.hoisted(() => {
  const f = { handler: (async () => new Response()) as typeof fetch };
  globalThis.fetch = (input, init) => f.handler(input, init);
  return f;
});

import { connectCalDAV, connectCardDAV, removeEventObject, removeVCard, saveEventObject, saveVCard } from "./dav";

const ORIGIN = "http://dav.test";
const AUTH = "Basic " + btoa("alice:token");

interface Seen { method: string; path: string; auth: string | null; ifMatch: string | null; body: string }
let seen: Seen[] = [];

// The smallest server that lets tsdav finish discovery: every PROPFIND answers
// the principal, both home sets and one collection of each kind.
function answer(path: string): string {
  const kind = path.startsWith("/carddav") ? "carddav" : "caldav";
  const type = kind === "caldav" ? "<C:calendar/>" : "<R:addressbook/>";
  return `<?xml version="1.0"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:R="urn:ietf:params:xml:ns:carddav">
<D:response><D:href>/${kind}/alice/</D:href><D:propstat><D:prop>
<D:current-user-principal><D:href>/${kind}/alice/</D:href></D:current-user-principal>
<C:calendar-home-set><D:href>/caldav/alice/</D:href></C:calendar-home-set>
<R:addressbook-home-set><D:href>/carddav/alice/</D:href></R:addressbook-home-set>
<D:resourcetype><D:collection/></D:resourcetype>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/${kind}/alice/one/</D:href><D:propstat><D:prop>
<D:displayname>One</D:displayname><D:resourcetype><D:collection/>${type}</D:resourcetype>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`;
}

beforeEach(() => {
  seen = [];
  vi.stubGlobal("location", { origin: ORIGIN });
  fake.handler = async (input, init = {}) => {
    const path = new URL(String(input)).pathname;
    const h = new Headers(init.headers);
    seen.push({
      method: init.method ?? "GET",
      path,
      auth: h.get("authorization"),
      ifMatch: h.get("if-match"),
      body: String(init.body ?? ""),
    });
    if (init.method === "PUT" || init.method === "DELETE") return new Response(null, { status: 204 });
    return new Response(answer(path), { status: 207, headers: { "content-type": "application/xml" } });
  };
});

afterEach(() => vi.unstubAllGlobals());

describe("connect", () => {
  it("finds the calendars and sends the credentials on every request", async () => {
    const { calendars } = await connectCalDAV({ username: "alice", password: "token" });
    expect(calendars.map((c) => c.url)).toEqual([`${ORIGIN}/caldav/alice/one/`]);
    expect(seen.length).toBeGreaterThan(0);
    for (const r of seen) expect(r.auth).toBe(AUTH);
  });

  it("finds the address books", async () => {
    const { books } = await connectCardDAV({ username: "alice", password: "token" });
    expect(books.map((b) => b.url)).toEqual([`${ORIGIN}/carddav/alice/one/`]);
  });
});

describe("writes", () => {
  it("carry the credentials, the new body and the ETag being replaced", async () => {
    const { calendars } = await connectCalDAV({ username: "alice", password: "token" });
    const { books } = await connectCardDAV({ username: "alice", password: "token" });
    seen = [];
    const ev = { url: `${ORIGIN}/caldav/alice/one/a.ics`, etag: '"1"' };
    await saveEventObject(calendars[0], ev, "UID:a");
    await saveEventObject(calendars[0], null, "UID:b");
    await removeEventObject(calendars[0], ev.url, ev.etag);
    await saveVCard(books[0], null, "UID:c");
    expect(seen).toEqual([
      { method: "PUT", path: "/caldav/alice/one/a.ics", auth: AUTH, ifMatch: '"1"', body: "UID:a" },
      { method: "PUT", path: "/caldav/alice/one/b.ics", auth: AUTH, ifMatch: null, body: "UID:b" },
      { method: "DELETE", path: "/caldav/alice/one/a.ics", auth: AUTH, ifMatch: '"1"', body: "" },
      { method: "PUT", path: "/carddav/alice/one/c.vcf", auth: AUTH, ifMatch: null, body: "UID:c" },
    ]);
  });

  it("fail when the server refuses them", async () => {
    const { calendars } = await connectCalDAV({ username: "alice", password: "token" });
    const { books } = await connectCardDAV({ username: "alice", password: "token" });
    const old = { url: `${ORIGIN}/caldav/alice/one/a.ics`, etag: '"old"' };
    for (const status of [412, 500]) {
      fake.handler = async () => new Response("", { status });
      await expect(saveEventObject(calendars[0], old, "UID:a")).rejects.toThrow();
      await expect(saveEventObject(calendars[0], null, "UID:a")).rejects.toThrow();
      await expect(removeEventObject(calendars[0], old.url, old.etag)).rejects.toThrow();
      await expect(saveVCard(books[0], old, "UID:a")).rejects.toThrow();
      await expect(removeVCard(books[0], old.url, old.etag)).rejects.toThrow();
    }
  });
});
