package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEnsureUserCreatesDefaultsAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	s := New(root)

	if err := s.EnsureUser("alice"); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	// Writing custom props must survive a second EnsureUser call.
	custom := []byte(`{"tag":"VCALENDAR","D:displayname":"Trabajo"}`)
	calDir := filepath.Join(root, "collection-root", "alice", "def-calendar")
	if err := os.WriteFile(filepath.Join(calDir, PropsFile), custom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatalf("EnsureUser (2nd): %v", err)
	}

	got, err := os.ReadFile(filepath.Join(calDir, PropsFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(custom) {
		t.Errorf("props were overwritten: got %s, want %s", got, custom)
	}

	cols, err := s.ListCollections("alice")
	if err != nil {
		t.Fatalf("ListCollections: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("got %d collections, want 2: %+v", len(cols), cols)
	}
	tags := map[string]string{}
	for _, c := range cols {
		tags[c.ID] = c.Tag
	}
	if tags["def-calendar"] != "VCALENDAR" || tags["def-addressbook"] != "VADDRESSBOOK" {
		t.Errorf("unexpected tags: %+v", tags)
	}
}

// TestReadsRealRadicaleProps is a compatibility regression against the exact
// .Radicale.props read from a live Radicale deployment (in a container,
// behind an OpenCloud proxy): the
// supported-calendar-component-set is a comma separated STRING, not a JSON
// array, and it must be written back in that same shape so the volume stays
// interchangeable in both directions.
func TestReadsRealRadicaleProps(t *testing.T) {
	raw := `{"C:supported-calendar-component-set": "VEVENT,VJOURNAL,VTODO", "D:displayname": "Personal Calendar", "tag": "VCALENDAR"}`
	var c Collection
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatalf("cannot read a real Radicale props file: %v", err)
	}
	if c.Tag != "VCALENDAR" || c.DisplayName != "Personal Calendar" {
		t.Errorf("parsed %+v, want the real values", c)
	}
	if strings.Join(c.Components, ",") != "VEVENT,VJOURNAL,VTODO" {
		t.Errorf("components = %v, want VEVENT,VJOURNAL,VTODO", c.Components)
	}

	out, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"C:supported-calendar-component-set": "VEVENT,VJOURNAL,VTODO"`) {
		t.Errorf("written props do not keep Radicale's string shape: %s", out)
	}
}

func TestLayoutMatchesRadicale(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteItem("alice", "def-calendar", "e1.ics", []byte("BEGIN:VCALENDAR\nEND:VCALENDAR\n")); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "collection-root", "alice", "def-calendar", "e1.ics")
	if _, err := os.Stat(want); err != nil {
		t.Errorf("item not at Radicale-compatible path %s: %v", want, err)
	}
}

func TestRejectsInvalidSegments(t *testing.T) {
	s := New(t.TempDir())
	bad := []string{"", ".", "..", "a/b", `a\b`}
	for _, b := range bad {
		if _, err := s.GetCollection("alice", b); err == nil {
			t.Errorf("GetCollection accepted %q", b)
		}
		if _, err := s.WriteItem("alice", b, "x.ics", []byte("x")); err == nil {
			t.Errorf("WriteItem accepted collection %q", b)
		}
		if _, err := s.WriteItem("alice", "def-calendar", b, []byte("x")); err == nil {
			t.Errorf("WriteItem accepted item %q", b)
		}
		if err := s.EnsureUser(b); err == nil {
			t.Errorf("EnsureUser accepted user %q", b)
		}
		if err := s.DeleteItem("alice", "def-calendar", b); err == nil {
			t.Errorf("DeleteItem accepted item %q", b)
		}
	}
}

func TestWriteItemIsAtomicAndLeavesNoTempFiles(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.WriteItem("alice", "def-calendar", "e1.ics", []byte(strings.Repeat("x", 100+i))); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "collection-root", "alice", "def-calendar")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s after atomic write", e.Name())
		}
	}
	if len(entries) != 2 { // .Radicale.props + e1.ics
		t.Errorf("unexpected directory content: %v", entries)
	}

	// A stray temp file (e.g. from a crashed writer) must not be served as an
	// item and must not be deleted by the server.
	if err := os.WriteFile(filepath.Join(dir, ".tmp-orphan"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	names, err := s.ListItems("alice", "def-calendar")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "e1.ics" {
		t.Errorf("ListItems returned %v, want [e1.ics]", names)
	}
}

func TestETagIsDeterministicAndContentAddressed(t *testing.T) {
	a := ETag([]byte("hola"))
	b := ETag([]byte("hola"))
	c := ETag([]byte("hola!"))
	if a != b {
		t.Errorf("ETag is not deterministic: %s != %s", a, b)
	}
	if a == c {
		t.Error("ETag did not change with content")
	}
	// The logical ETag is unquoted: the DAV layer quotes it when it puts it on
	// the wire, and quoting it here too would emit "\"hex\"".
	if strings.ContainsAny(a, `"`) || len(a) != 64 {
		t.Errorf("ETag %s is not an unquoted sha256", a)
	}
	if got, want := QuotedETag([]byte("hola")), `"`+a+`"`; got != want {
		t.Errorf("QuotedETag = %s, want %s", got, want)
	}
}

func TestItemETagAndWriteItemErrors(t *testing.T) {
	s := New(t.TempDir())
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}
	content := []byte("BEGIN:VCALENDAR\nEND:VCALENDAR\n")
	if _, err := s.WriteItem("alice", "def-calendar", "e1.ics", content); err != nil {
		t.Fatal(err)
	}
	etag, err := s.ItemETag("alice", "def-calendar", "e1.ics")
	if err != nil {
		t.Fatalf("ItemETag: %v", err)
	}
	if etag != ETag(content) {
		t.Errorf("ItemETag = %s, want %s", etag, ETag(content))
	}

	if _, err := s.ItemETag("alice", "def-calendar", "missing.ics"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ItemETag on missing item = %v, want os.ErrNotExist", err)
	}

	// Writing into a collection that does not exist must fail instead of
	// creating a stray directory.
	if _, err := s.WriteItem("alice", "no-such-collection", "e1.ics", content); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WriteItem into missing collection = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "collection-root", "alice", "no-such-collection")); !errors.Is(err, os.ErrNotExist) {
		t.Error("WriteItem created a directory for a missing collection")
	}

	if err := s.DeleteItem("alice", "def-calendar", "missing.ics"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DeleteItem on missing item = %v, want os.ErrNotExist", err)
	}
}

func TestCreateCollectionRejectsExisting(t *testing.T) {
	s := New(t.TempDir())
	c := Collection{ID: "trabajo", Tag: "VCALENDAR", DisplayName: "Trabajo"}
	if err := s.CreateCollection("alice", c); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCollection("alice", c); !errors.Is(err, os.ErrExist) {
		t.Errorf("second CreateCollection = %v, want os.ErrExist", err)
	}
	got, err := s.GetCollection("alice", "trabajo")
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayName != "Trabajo" || got.Tag != "VCALENDAR" {
		t.Errorf("round-tripped collection is %+v", got)
	}
	if err := s.DeleteCollection("alice", "trabajo"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCollection("alice", "trabajo"); err == nil {
		t.Error("collection still readable after delete")
	}
}

// TestReservedNamesAreRefused mirrors Radicale's
// pathutils.is_safe_filesystem_path_component: a collection's own metadata file
// and the files an atomic write uses must never be reachable through the store
// API, whichever call is used.
func TestReservedNamesAreRefused(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{PropsFile, ".hidden.ics", ".Radicale.cache", "trailing~"} {
		if ValidName(name) {
			t.Errorf("ValidName(%q) = true, want false", name)
		}
		if _, err := s.WriteItem("alice", "def-calendar", name, []byte("x")); err == nil {
			t.Errorf("WriteItem(%q) succeeded, want an error", name)
		}
		if _, err := s.ReadItem("alice", "def-calendar", name); err == nil {
			t.Errorf("ReadItem(%q) succeeded, want an error", name)
		}
		if err := s.DeleteItem("alice", "def-calendar", name); err == nil {
			t.Errorf("DeleteItem(%q) succeeded, want an error", name)
		}
		if _, err := s.GetCollection("alice", name); err == nil {
			t.Errorf("GetCollection(%q) succeeded, want an error", name)
		}
		if err := s.CreateCollection("alice", Collection{ID: name, Tag: "VCALENDAR"}); err == nil {
			t.Errorf("CreateCollection(%q) succeeded, want an error", name)
		}
	}

	// The metadata file of a live collection survives a delete attempt.
	props := filepath.Join(root, "collection-root", "alice", "def-calendar", PropsFile)
	before, err := os.ReadFile(props)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteItem("alice", "def-calendar", PropsFile); err == nil {
		t.Fatal("DeleteItem on the metadata file reported success")
	}
	after, err := os.ReadFile(props)
	if err != nil {
		t.Fatalf("metadata file is gone after DeleteItem: %v", err)
	}
	if string(before) != string(after) {
		t.Error("metadata file changed")
	}

	// Hidden and reserved names are not listed, ordinary ones are.
	if _, err := s.WriteItem("alice", "def-calendar", "e1.ics", []byte("x")); err != nil {
		t.Fatal(err)
	}
	hidden := filepath.Join(root, "collection-root", "alice", "def-calendar", ".hidden.ics")
	if err := os.WriteFile(hidden, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	items, err := s.ListItems("alice", "def-calendar")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0] != "e1.ics" {
		t.Errorf("ListItems = %v, want [e1.ics]", items)
	}
}

func TestSyncStateRoundTripAndPruning(t *testing.T) {
	s := New(t.TempDir())
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}
	tok := strings.Repeat("ab", 32)
	if err := s.SaveSyncState("alice", "def-calendar", tok, map[string]string{"a.ics": "1"}); err != nil {
		t.Fatalf("SaveSyncState: %v", err)
	}
	got, err := s.LoadSyncState("alice", "def-calendar", tok)
	if err != nil || got["a.ics"] != "1" {
		t.Fatalf("LoadSyncState = %v, %v", got, err)
	}
	for _, bad := range []string{"", "../../x", strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		if err := s.SaveSyncState("alice", "def-calendar", bad, nil); err == nil {
			t.Errorf("SaveSyncState accepted token %q", bad)
		}
		if _, err := s.LoadSyncState("alice", "def-calendar", bad); err == nil {
			t.Errorf("LoadSyncState accepted token %q", bad)
		}
	}
	// The history is bounded.
	for i := 0; i < syncKeep+20; i++ {
		tok := fmt.Sprintf("%064x", i+1)
		if err := s.SaveSyncState("alice", "def-calendar", tok, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(s.Root, "collection-root", "alice", "def-calendar", SyncDir))
	if len(entries) > syncKeep {
		t.Errorf("%d snapshots kept, cap is %d", len(entries), syncKeep)
	}
	// The history directory is not an item.
	items, _ := s.ListItems("alice", "def-calendar")
	if len(items) != 0 {
		t.Errorf("ListItems = %v, want none", items)
	}
}

func TestObjectUID(t *testing.T) {
	cases := map[string]string{
		"BEGIN:VCALENDAR\r\nUID:cal-level\r\nBEGIN:VTIMEZONE\r\nTZID:x\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nBEGIN:VALARM\r\nUID:alarm\r\nEND:VALARM\r\nUID:the-\r\n event\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n": "the-event",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID;VALUE=text:card-1\r\nFN:x\r\nEND:VCARD\r\n": "card-1",
		"BEGIN:VCALENDAR\nBEGIN:VTODO\nUID:lf-only\nEND:VTODO\nEND:VCALENDAR\n":        "lf-only",
		"BEGIN:VCARD\r\nUID;X-A=\"b:c\":quoted\r\nEND:VCARD\r\n":                       "quoted",
		"BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n":                                         "",
	}
	for raw, want := range cases {
		if got := ObjectUID([]byte(raw)); got != want {
			t.Errorf("ObjectUID(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCreateCollectionIsAtomic(t *testing.T) {
	s := New(t.TempDir())
	c := Collection{ID: "nuevo", Tag: "VCALENDAR", DisplayName: "uno"}
	if err := s.CreateCollection("alice", c); err != nil {
		t.Fatal(err)
	}
	c.DisplayName = "dos"
	if err := s.CreateCollection("alice", c); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second CreateCollection = %v, want ErrExist", err)
	}
	got, _ := s.GetCollection("alice", "nuevo")
	if got.DisplayName != "uno" {
		t.Errorf("the second create overwrote the props: %q", got.DisplayName)
	}
}

// TestLockTwoCollectionsNeverBlocks: with 64 stripes, some of these 200 pairs
// share one, and others come in the opposite order.
func TestLockTwoCollectionsNeverBlocks(t *testing.T) {
	s := New(t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := range 200 {
			a, b := fmt.Sprintf("c%d", i), fmt.Sprintf("c%d", i+1)
			for _, pair := range [][2]string{{a, b}, {b, a}, {a, a}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					s.LockTwoCollections("alice", pair[0], pair[1])()
				}()
			}
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock")
	}
}
