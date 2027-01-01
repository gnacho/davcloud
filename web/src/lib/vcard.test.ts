import { describe, expect, it } from "vitest";
import { buildVCard, editVCard, parseVCard } from "./vcard";

describe("buildVCard", () => {
  it("writes a vCard 3.0 with CRLF lines and the given UID", () => {
    const vcf = buildVCard({ uid: "u1", fn: "Ana", email: "a@x.es", tel: "600", note: "nota" });
    const lines = vcf.trimEnd().split("\r\n");
    expect(lines[0]).toBe("BEGIN:VCARD");
    expect(lines[1]).toBe("VERSION:3.0");
    expect(lines).toContain("UID:u1");
    expect(lines).toContain("FN:Ana");
    expect(lines).toContain("EMAIL;TYPE=home:a@x.es");
    expect(lines).toContain("TEL;TYPE=cell:600");
    expect(lines).toContain("NOTE:nota");
    expect(lines[lines.length - 1]).toBe("END:VCARD");
    // vCard 3.0 has no KIND property (that is 4.0).
    expect(vcf).not.toContain("KIND:");
  });

  it("escapes backslash, semicolon, comma and newlines per RFC 6350", () => {
    const vcf = buildVCard({ uid: "u2", fn: "ok", note: "a\\b;c,d\ne" });
    const note = vcf.split("\r\n").find((l) => l.startsWith("NOTE:"));
    expect(note).toBe("NOTE:a\\\\b\\;c\\,d\\ne");
  });

  it("generates a UID when none is given", () => {
    const vcf = buildVCard({ fn: "Ana" });
    expect(vcf.split("\r\n").some((l) => /^UID:[0-9a-f-]{36}$/.test(l))).toBe(true);
  });
});

describe("parseVCard", () => {
  it("reads and unescapes the main fields", () => {
    const vcf = [
      "BEGIN:VCARD",
      "VERSION:3.0",
      "UID:u3",
      "FN:Ana Prueba",
      "EMAIL;TYPE=HOME:ana@example.com",
      "TEL;TYPE=CELL:600000000",
      "NOTE:Linea1\\nLinea2\\, con coma\\; y punto y coma",
      "END:VCARD",
      "",
    ].join("\r\n");
    const c = parseVCard(vcf, "http://x/u3.vcf", '"etag"');
    expect(c.uid).toBe("u3");
    expect(c.fn).toBe("Ana Prueba");
    expect(c.email).toBe("ana@example.com");
    expect(c.tel).toBe("600000000");
    expect(c.note).toBe("Linea1\nLinea2, con coma; y punto y coma");
    expect(c.url).toBe("http://x/u3.vcf");
    expect(c.etag).toBe('"etag"');
  });

  it("survives a card without the optional fields", () => {
    const c = parseVCard("BEGIN:VCARD\r\nUID:u4\r\nFN:X\r\nEND:VCARD\r\n", "u", "e");
    expect(c.email).toBeUndefined();
    expect(c.tel).toBeUndefined();
    expect(c.note).toBeUndefined();
  });
});

describe("editVCard", () => {
  const long = "NOTE:" + "x".repeat(70) + "\r\n " + "y".repeat(40);
  const stored = [
    "BEGIN:VCARD",
    "VERSION:3.0",
    "UID:u",
    "FN:Ana García",
    "N:García;Ana;María;Dra.;",
    "EMAIL;TYPE=WORK;TYPE=PREF:ana@work.example",
    "EMAIL;TYPE=HOME:ana@home.example",
    "item1.TEL:600",
    "item1.X-ABLabel:Boat",
    "TEL;TYPE=CELL:700",
    "ORG:ACME;Sales",
    "PHOTO;ENCODING=b;TYPE=JPEG:AAAA",
    " BBBB",
    long,
    "END:VCARD",
    "",
  ].join("\r\n");
  const edit = (change: object) => editVCard(stored, { ...parseVCard(stored, "", ""), ...change });

  it("gives back the same bytes when nothing changes", () => {
    expect(edit({})).toBe(stored);
  });

  it("only touches the line of the field", () => {
    expect(edit({ email: "new@work.example" })).toBe(stored.replace("ana@work.example", "new@work.example"));
    expect(edit({ tel: "601" })).toBe(stored.replace("item1.TEL:600", "item1.TEL:601"));
  });

  it("removes a cleared field with its label", () => {
    expect(edit({ tel: "" })).toBe(stored.replace("item1.TEL:600\r\nitem1.X-ABLabel:Boat\r\n", ""));
  });

  it("updates N with the name, which some clients show", () => {
    const out = edit({ fn: "Ana López Ruiz" });
    expect(out).toContain("\r\nFN:Ana López Ruiz\r\n");
    expect(out).toContain("\r\nN:López Ruiz;Ana;;;\r\n");
    expect(out).toContain("ORG:ACME;Sales");
  });

  it("folds long lines at 75 bytes and reads them back", () => {
    const note = "ñandú 🎉, ".repeat(30).trim();
    const out = edit({ note });
    for (const l of out.split("\r\n")) expect(new TextEncoder().encode(l).length).toBeLessThanOrEqual(75);
    expect(parseVCard(out, "", "").note).toBe(note);
  });
});
