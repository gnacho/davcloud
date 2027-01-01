import {
  createAccount,
  getBasicAuthHeaders,
  fetchCalendars,
  fetchCalendarObjects,
  createCalendarObject,
  updateCalendarObject,
  deleteCalendarObject,
  fetchAddressBooks,
  fetchVCards,
  createVCard,
  updateVCard,
  deleteVCard,
} from "tsdav";
import type { DAVAccount, DAVCalendar, DAVAddressBook } from "tsdav";

export interface Creds {
  username: string;
  password: string; // OpenCloud app token
}

// The standalone functions of tsdav do not remember the credentials the way its
// client object does, so every call below has to pass them.
let headers: Record<string, string> = {};

// tsdav hands back the response without looking at it, so a refused write would
// look like a saved one.
async function written(request: Promise<Response>) {
  const res = await request;
  if (res.ok) return;
  if (res.status === 412) throw new Error("Ha cambiado en otro dispositivo. Cierra, revisa la versión nueva y repite el cambio.");
  throw new Error(`El servidor no lo ha guardado (error ${res.status}).`);
}

async function connect(accountType: "caldav" | "carddav", creds: Creds): Promise<DAVAccount> {
  headers = getBasicAuthHeaders(creds);
  // Same origin in production and in dev, where vite proxies both prefixes.
  return createAccount({
    account: { serverUrl: `${location.origin}/${accountType}`, accountType },
    headers,
  });
}

export async function connectCalDAV(creds: Creds) {
  const account = await connect("caldav", creds);
  const calendars = await fetchCalendars({ account, headers });
  return { account, calendars };
}

export async function connectCardDAV(creds: Creds) {
  const account = await connect("carddav", creds);
  const books = await fetchAddressBooks({ account, headers });
  return { account, books };
}

export async function loadCalendarObjects(calendar: DAVCalendar) {
  return (await fetchCalendarObjects({ calendar, headers })) as {
    url: string;
    etag: string;
    data: string;
    calendar: DAVCalendar;
  }[];
}

export async function saveEventObject(
  calendar: DAVCalendar,
  existing: { url: string; etag: string } | null,
  ics: string
) {
  if (existing) {
    await written(
      updateCalendarObject({
        calendarObject: { url: existing.url, etag: existing.etag, data: ics },
        headers,
      })
    );
  } else {
    const uid = extractUID(ics) ?? crypto.randomUUID();
    await written(
      createCalendarObject({
        calendar,
        filename: `${uid}.ics`,
        iCalString: ics,
        headers,
      })
    );
  }
}

export async function removeEventObject(calendar: DAVCalendar, url: string, etag: string) {
  await written(deleteCalendarObject({ calendarObject: { url, etag, data: "" }, headers }));
}

export async function loadVCards(book: DAVAddressBook) {
  return (await fetchVCards({ addressBook: book, headers })) as {
    url: string;
    etag: string;
    data: string;
  }[];
}

export async function saveVCard(
  book: DAVAddressBook,
  existing: { url: string; etag: string } | null,
  vcf: string
) {
  const uid = extractUID(vcf) ?? crypto.randomUUID();
  const filename = `${uid}.vcf`;
  if (existing) {
    await written(updateVCard({ vCard: { url: existing.url, etag: existing.etag, data: vcf }, headers }));
  } else {
    await written(createVCard({ addressBook: book, filename, vCardString: vcf, headers }));
  }
  return filename;
}

export async function removeVCard(book: DAVAddressBook, url: string, etag: string) {
  await written(deleteVCard({ vCard: { url, etag, data: "" }, headers }));
}

function extractUID(icsOrVcf: string): string | null {
  const m = icsOrVcf.match(/^UID:(.+)$/im);
  return m ? m[1].trim() : null;
}
