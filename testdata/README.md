# Shared vectors

The server (Go) and the web UI (TypeScript) read the same files with different
parsers. Both test suites load these vectors, so the two cannot drift apart
unnoticed.

- `ics-vectors.json`: what an iCalendar object is read as. `expected` is `null`
  when the server must refuse to store it, and the web UI skips those.
- `vcard-vectors.json`: the same for vCards.
- `recurrence-vectors.json`: whether the object has an occurrence inside each
  window.

`expected` is the right answer by the RFC, written by hand and not recorded from
either side. When one side gets it wrong, a `server` or `web` field holds what it
answers today and why. That test fails once the difference goes away, so the
field is removed together with the bug.

A file that a user reports goes in here before the fix, with names and addresses
replaced.
