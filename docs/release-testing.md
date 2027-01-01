# Checks before a release

CI covers the protocol, the container image, and an upgrade from the last
release over existing data (`deploy/test-upgrade.sh`). This list is what it
cannot see: real clients, a real proxy and a real volume. Run it with the binary
that is going to be released, against a copy of the data or a test user.

When a user reports a file that goes wrong, add it to the tests before writing
the fix, with names and addresses replaced.

## Server

| Do | Expect |
| --- | --- |
| Copy the production volume, take `sha256sum` of every file, start the new binary on the copy and list every collection | Same hashes, apart from new files in `.davcloud-sync` |
| `PROPFIND` a home set through the proxy with an app token | 207, and the hrefs carry the public prefix (`/caldav/...`) |
| The same request through the proxy with no credentials | 401 |
| `PROPFIND` the home set of another user | 403 |
| Ask for `/.well-known/caldav` and `/.well-known/carddav` through the proxy | Redirect to the matching endpoint |
| Go back to the previous binary on the same volume, after writing with the new one | Everything is listed, including what the new one wrote |

Do not repeat unauthenticated requests against the public host: a fail2ban in
front of it will ban the address.

## Clients

Do these in DAVx5 (calendar and contacts), in Thunderbird and in one Apple
client. Check each change in a second client, not only in the one that made it.

| Do | Expect |
| --- | --- |
| Sync an account that was already set up before the upgrade | No errors, no duplicates, no full download again |
| Add a new account from the host name only | Calendars and address books are found |
| Create a timed event, an all-day event and one in another time zone | Same day and hour in the second client |
| Create a weekly event that crosses a clock change | The local hour does not move |
| Edit one occurrence of a series, then delete another | Only those two change |
| Edit the same event in two clients without syncing in between | One wins or the client reports a conflict, and nothing disappears in silence |
| Create a contact with photo, birthday, two phones and an accent in the name, then edit one phone elsewhere | The rest of the card stays |
| Delete an event and a contact | They go away in the second client and do not come back after a sync |
| Rename a calendar and change its colour | Both reach the second client |
| With `-push-url` set and a UnifiedPush app on the phone, change an event in another client | DAVx5 syncs within seconds without touching it |

## Built-in web UI

Only served without `-dav-root`.

| Do | Expect |
| --- | --- |
| Sign in with user name and app token | The calendars are listed |
| Create an event and a contact, and reload | Both are still there, and another client sees them |

## After publishing

| Do | Expect |
| --- | --- |
| Download the binary from the release and run `sha256sum -c` | OK |
| `-version` on the binary and on the container image | The new version, not `dev` |
| Replace the binary in production and restart | The service is active, and a client syncs without errors |
