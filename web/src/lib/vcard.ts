export interface ContactDraft {
  uid?: string;
  fn: string;
  email?: string;
  tel?: string;
  note?: string;
}

export interface Contact extends ContactDraft {
  url: string;
  etag: string;
  raw: string;
}

interface Line {
  raw: string; // as stored, with its folds
  group: string; // "item1", or empty
  name: string; // upper case
  head: string; // everything before the value, colon excluded
  value: string; // still escaped
}

function esc(s: string): string {
  return s
    .replace(/\\/g, "\\\\")
    .replace(/;/g, "\\;")
    .replace(/,/g, "\\,")
    .replace(/\r?\n/g, "\\n");
}

const unesc = (s: string) => s.replace(/\\(.)/g, (_, c) => (c === "n" || c === "N" ? "\n" : c));

// fold cuts a line at 75 bytes, never inside a character (RFC 6350 section 3.2).
function fold(line: string): string {
  const size = new TextEncoder();
  let out = "";
  let used = 0;
  for (const ch of line) {
    const n = size.encode(ch).length;
    if (used + n > 75) {
      out += "\r\n ";
      used = 1;
    }
    out += ch;
    used += n;
  }
  return out;
}

// A value starts at the first colon outside quotes.
const LINE = /^(?:([\w-]+)\.)?([\w-]+)((?:"[^"]*"|[^":])*):([\s\S]*)$/;

function parseLine(raw: string): Line {
  const text = raw.replace(/\r?\n[ \t]/g, "");
  const m = text.match(LINE);
  if (!m) return { raw, group: "", name: "", head: "", value: "" };
  const value = m[4];
  return { raw, group: m[1] ?? "", name: m[2].toUpperCase(), head: text.slice(0, text.length - value.length - 1), value };
}

function lines(vcf: string): Line[] {
  return vcf.split(/\r?\n(?![ \t])/).filter((l) => l.trim()).map(parseLine);
}

const write = (head: string, value: string): Line => parseLine(fold(`${head}:${value}`));

// nameOf fills N, which vCard 3.0 requires and some clients show instead of FN.
// Given name and surname read together give back the full name.
function nameOf(fn: string): string {
  const [given, ...rest] = fn.trim().split(/\s+/);
  return `${esc(rest.join(" "))};${esc(given)};;;`;
}

const DEFAULT_HEAD = { FN: "FN", EMAIL: "EMAIL;TYPE=home", TEL: "TEL;TYPE=cell", NOTE: "NOTE" };

export function buildVCard(d: ContactDraft): string {
  return editVCard(`BEGIN:VCARD\r\nVERSION:3.0\r\nUID:${d.uid ?? crypto.randomUUID()}\r\nEND:VCARD\r\n`, d);
}

// editVCard applies the draft to a stored card. Only the lines that change are
// written again: the other numbers, the photo and whatever this form does not
// know about stay byte for byte.
export function editVCard(raw: string, d: ContactDraft): string {
  let card = lines(raw);
  const before = parseVCard(raw, "", "");

  const set = (name: keyof typeof DEFAULT_HEAD, old: string | undefined, value: string | undefined) => {
    const next = value?.trim() ?? "";
    if (next === (old ?? "").trim()) return;
    const i = card.findIndex((l) => l.name === name);
    if (!next) {
      const { group } = card[i];
      card.splice(i, 1);
      // The label of a removed line describes nothing.
      if (group) card = card.filter((l) => l.group !== group || l.name !== "X-ABLABEL");
    } else if (i >= 0) {
      card[i] = write(card[i].head, esc(next));
    } else {
      card.splice(card.length - 1, 0, write(DEFAULT_HEAD[name], esc(next)));
    }
  };

  const renamed = d.fn.trim() !== (before.fn === NO_NAME ? "" : before.fn).trim();
  set("FN", before.fn === NO_NAME ? "" : before.fn, d.fn);
  if (renamed && d.fn.trim()) {
    const i = card.findIndex((l) => l.name === "N");
    const n = write("N", nameOf(d.fn));
    if (i >= 0) card[i] = n;
    else card.splice(card.findIndex((l) => l.name === "FN") + 1, 0, n);
  }
  set("EMAIL", before.email, d.email);
  set("TEL", before.tel, d.tel);
  set("NOTE", before.note, d.note);

  const rev = card.findIndex((l) => l.name === "REV");
  if (rev >= 0) card[rev] = write("REV", new Date().toISOString().replace(/[-:]|\.\d+/g, ""));
  return card.map((l) => l.raw).join("\r\n") + "\r\n";
}

const NO_NAME = "(sin nombre)";

export function parseVCard(vcf: string, url: string, etag: string): Contact {
  const card = lines(vcf);
  const get = (name: string): string | undefined => {
    const line = card.find((l) => l.name === name);
    return line && unesc(line.value).trim();
  };
  return {
    url,
    etag,
    raw: vcf,
    uid: get("UID"),
    fn: get("FN") || NO_NAME,
    email: get("EMAIL"),
    tel: get("TEL"),
    note: get("NOTE"),
  };
}
