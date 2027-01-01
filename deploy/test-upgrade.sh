#!/usr/bin/env bash
# Replaces one davcloud binary with another over the same data directory and
# checks that nothing a client already has changes. CI runs it with the last
# release as OLD and the working tree as NEW.
#
#   deploy/test-upgrade.sh OLD_BINARY NEW_BINARY
set -euo pipefail

old=$(realpath "$1")
new=$(realpath "$2")
port=${PORT:-15299}
base="http://127.0.0.1:${port}"
cal="/caldav/alice/work"
book="/carddav/alice/def-addressbook"

work=$(mktemp -d)
data="$work/data"
pid=""
cleanup() {
  status=$?
  [ -z "$pid" ] || kill "$pid" 2>/dev/null || true
  if [ "$status" -ne 0 ] && [ -f "$work/log" ]; then cat "$work/log" >&2; fi
  rm -rf "$work"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }

start() {
  "$1" -addr "127.0.0.1:${port}" -data-dir "$data" -dev-user alice >>"$work/log" 2>&1 &
  pid=$!
  for _ in $(seq 1 50); do
    kill -0 "$pid" 2>/dev/null || fail "$1 exited at start"
    if curl -fsS -o /dev/null -X PROPFIND -H 'Depth: 0' "$base/caldav/" 2>/dev/null; then return; fi
    sleep 0.1
  done
  fail "$1 never answered"
}
stop() { kill "$pid"; wait "$pid" 2>/dev/null || true; pid=""; }

# req EXPECTED_STATUS METHOD PATH [curl args...]: prints the body.
req() {
  local want=$1 method=$2 path=$3 got
  shift 3
  got=$(curl -sS -o "$work/body" -w '%{http_code}' -X "$method" "$@" "$base$path")
  [ "$got" = "$want" ] || fail "$method $path answered $got, expected $want: $(cat "$work/body")"
  cat "$work/body"
}
put() { req 201 PUT "$1" -H "Content-Type: $2" --data-binary "@$3" >/dev/null; }
etag() { curl -fsS -o /dev/null -D - "$base$1" | tr -d '\r' | sed -n 's/^[Ee][Tt][Aa][Gg]: //p'; }
sync_since() {
  req 207 REPORT "$cal/" -H 'Content-Type: application/xml' --data-binary \
    "<D:sync-collection xmlns:D=\"DAV:\"><D:sync-token>$1</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>"
}
token_of() { grep -oE '<([A-Za-z]+:)?sync-token[^>]*>[^<]+' | sed 's/.*>//' | tail -1; }
props() {
  req 207 PROPFIND "$cal/" -H 'Depth: 0' -H 'Content-Type: application/xml' --data-binary \
    '<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:A="http://apple.com/ns/ical/"><D:prop><D:displayname/><C:calendar-description/><A:calendar-color/></D:prop></D:propfind>'
}
tree_sum() { (cd "$data" && find . -type f -not -path '*/.Radicale.cache/*' -print0 | sort -z | xargs -0 sha256sum); }

crlf() { sed 's/$/\r/' >"$1"; }

# A property no parser knows, a folded line and bare LF endings: the server
# promises to hand back the bytes it was given, whatever they are.
crlf "$work/single.ics" <<'ICS'
BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//davcloud//upgrade//EN
BEGIN:VEVENT
UID:single@example.com
DTSTAMP:20260101T000000Z
DTSTART:20260110T090000Z
DTEND:20260110T100000Z
X-SOMETHING-ODD;X-PARAM="a;b":kept as it is
SUMMARY:A line long enough to be folded by the client that wrote it, with a
  few more words and an accent: reunión
END:VEVENT
END:VCALENDAR
ICS
crlf "$work/series.ics" <<'ICS'
BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//davcloud//upgrade//EN
BEGIN:VEVENT
UID:series
DTSTAMP:20260101T000000Z
DTSTART:20260105T090000Z
DTEND:20260105T100000Z
RRULE:FREQ=WEEKLY;COUNT=6
SUMMARY:Weekly
END:VEVENT
BEGIN:VEVENT
UID:series
DTSTAMP:20260101T000000Z
RECURRENCE-ID:20260126T090000Z
DTSTART:20260126T110000Z
DTEND:20260126T120000Z
SUMMARY:Moved
END:VEVENT
END:VCALENDAR
ICS
printf 'BEGIN:VCARD\nVERSION:3.0\nUID:ana\nFN:Ana Núñez\nN:Núñez;Ana;;;\nTEL;TYPE=CELL:600000000\nEND:VCARD\n' >"$work/ana.vcf"
sed 's/UID:single@example.com/UID:gone/' "$work/single.ics" >"$work/gone.ics"
sed 's/UID:single@example.com/UID:later/' "$work/single.ics" >"$work/later.ics"

echo "== $("$old" -version)"
start "$old"
req 201 MKCALENDAR "$cal/" -H 'Content-Type: application/xml' --data-binary \
  '<C:mkcalendar xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:" xmlns:A="http://apple.com/ns/ical/"><D:set><D:prop><D:displayname>Work &amp; travel</D:displayname><C:calendar-description>Kept across versions</C:calendar-description><A:calendar-color>#33b679ff</A:calendar-color></D:prop></D:set></C:mkcalendar>' >/dev/null
req 207 PROPFIND /carddav/alice/ -H 'Depth: 1' >/dev/null
put "$cal/a-name-that-is-not-the-uid.ics" text/calendar "$work/single.ics"
put "$cal/series.ics" text/calendar "$work/series.ics"
put "$cal/gone.ics" text/calendar "$work/gone.ics"
put "$book/ana.vcf" text/vcard "$work/ana.vcf"
before_delete=$(sync_since "" | token_of)
req 204 DELETE "$cal/gone.ics" >/dev/null
token=$(sync_since "" | token_of)
[ -n "$token" ] && [ "$token" != "$before_delete" ] || fail "no usable sync token from the old version"
props >"$work/props.old"
grep -q 'Work &amp; travel' "$work/props.old" || fail "the old version did not keep the collection name"
grep -q '33b679' "$work/props.old" || fail "the old version did not keep the colour"
single_etag=$(etag "$cal/a-name-that-is-not-the-uid.ics")
series_etag=$(etag "$cal/series.ics")
ana_etag=$(etag "$book/ana.vcf")
stop
tree_sum >"$work/tree.old"

echo "== $("$new" -version)"
start "$new"

same() {
  req 200 GET "$1" >/dev/null
  cmp "$work/body" "$2" || fail "$1 is not byte identical"
  [ "$(etag "$1")" = "$3" ] || fail "$1 changed its ETag"
}
same "$cal/a-name-that-is-not-the-uid.ics" "$work/single.ics" "$single_etag"
same "$cal/series.ics" "$work/series.ics" "$series_etag"
same "$book/ana.vcf" "$work/ana.vcf" "$ana_etag"
ok "objects are byte identical and keep their ETag"

props >"$work/props.new"
for want in 'Work &amp; travel' 'Kept across versions' '33b679'; do
  grep -q "$want" "$work/props.new" || fail "the collection lost \"$want\": $(cat "$work/props.new")"
done
ok "the collection keeps its name, description and colour"

req 404 GET "$cal/gone.ics" >/dev/null
ok "the deleted object stays deleted"

changes=$(sync_since "$token")
! grep -q '\.ics' <<<"$changes" || fail "a token from before the upgrade reports changes: $changes"
changes=$(sync_since "$before_delete")
grep -q 'gone.ics' <<<"$changes" || fail "a token from before the delete does not report it: $changes"
ok "sync tokens from before the upgrade still work"

tree_sum >"$work/tree.new"
diff "$work/tree.old" "$work/tree.new" || fail "starting and reading rewrote files on disk"
ok "starting and reading left the files alone"

sed 's/SUMMARY:Weekly/SUMMARY:Renamed/' "$work/series.ics" >"$work/edited.ics"
req 412 PUT "$cal/series.ics" -H 'If-Match: "stale"' -H 'Content-Type: text/calendar' --data-binary "@$work/edited.ics" >/dev/null
req 204 PUT "$cal/series.ics" -H "If-Match: $series_etag" -H 'Content-Type: text/calendar' --data-binary "@$work/edited.ics" >/dev/null
put "$cal/later.ics" text/calendar "$work/later.ics"
changes=$(sync_since "$token")
for want in series.ics later.ics; do
  grep -q "$want" <<<"$changes" || fail "$want is missing from the sync: $changes"
done
ok "a client can keep writing with the ETag and token it had"
stop
