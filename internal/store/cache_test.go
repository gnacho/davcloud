//go:build linux

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func cacheStore(t *testing.T) (*Store, string) {
	t.Helper()
	s := New(t.TempDir())
	if err := s.EnsureUser("alice"); err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(s.Root, "collection-root", "alice", "def-calendar")
}

func object(uid, title string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nSUMMARY:" + title + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// check compares what the store says of a.ics with its content.
func check(t *testing.T, s *Store, what, uid string, data []byte) {
	t.Helper()
	if got, err := s.ItemETag("alice", "def-calendar", "a.ics"); err != nil || got != ETag(data) {
		t.Errorf("%s: stale ETag (%v)", what, err)
	}
	if name, err := s.FindUID("alice", "def-calendar", uid); err != nil || name != "a.ics" {
		t.Errorf("%s: FindUID = %q, %v", what, name, err)
	}
}

func (s *Store) cached(dir string) int { return len(s.items.colls[dir]) }

// Every edit keeps the size, and puts the modification time back.
func TestCacheSeesOutsideEdits(t *testing.T) {
	s, dir := cacheStore(t)
	p := filepath.Join(dir, "a.ics")
	old := time.Now().Add(-time.Hour)
	restore := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	// Right after a write nothing is trusted, whatever the modification time.
	write(t, p, object("u1", "one"))
	restore(p)
	check(t, s, "new", "u1", object("u1", "one"))
	if s.cached(dir) != 0 {
		t.Fatal("cached an item that has just changed")
	}
	write(t, p, object("u2", "two"))
	restore(p)
	check(t, s, "edited at once", "u2", object("u2", "two"))

	time.Sleep(settled + 50*time.Millisecond)
	check(t, s, "settled", "u2", object("u2", "two"))
	if s.cached(dir) != 1 {
		t.Fatal("a settled item is not cached")
	}
	write(t, p, object("u3", "six"))
	restore(p)
	check(t, s, "edited in place", "u3", object("u3", "six"))
	if name, _ := s.FindUID("alice", "def-calendar", "u2"); name != "" {
		t.Error("the old UID is still taken")
	}

	// Replaced by a file whose change is older than the cached one.
	tmp := filepath.Join(dir, ".other")
	write(t, tmp, object("u4", "ten"))
	restore(tmp)
	time.Sleep(settled + 50*time.Millisecond)
	check(t, s, "settled again", "u3", object("u3", "six"))
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	check(t, s, "replaced", "u4", object("u4", "ten"))
}

func TestCacheIsUsedAndForgets(t *testing.T) {
	s, dir := cacheStore(t)
	p := filepath.Join(dir, "a.ics")
	write(t, p, object("u1", "one"))
	write(t, filepath.Join(dir, "b.ics"), object("u2", "two"))
	time.Sleep(settled + 50*time.Millisecond)
	_, _ = s.FindUID("alice", "def-calendar", "none")

	// Seen from inside: a planted value comes back only if nothing was read.
	it := s.items.colls[dir]["a.ics"]
	it.etag = "planted"
	s.items.put(dir, "a.ics", it)
	if got, _ := s.ItemETag("alice", "def-calendar", "a.ics"); got != "planted" {
		t.Error("the item was read again")
	}

	if err := s.DeleteItem("alice", "def-calendar", "a.ics"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ItemETag("alice", "def-calendar", "a.ics"); !os.IsNotExist(err) {
		t.Errorf("a deleted item: %v", err)
	}
	if _, err := s.ListItems("alice", "def-calendar"); err != nil {
		t.Fatal(err)
	}
	if n := s.cached(dir); n != 1 {
		t.Errorf("%d items cached after a delete", n)
	}
	if err := s.DeleteCollection("alice", "def-calendar"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.items.colls[dir]; ok {
		t.Error("a deleted collection is still cached")
	}
}

// An item that stops being readable has to fail, not to come from the cache.
func TestCacheUnreadableItem(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	s, dir := cacheStore(t)
	p := filepath.Join(dir, "a.ics")
	write(t, p, object("u1", "one"))
	time.Sleep(settled + 50*time.Millisecond)
	check(t, s, "settled", "u1", object("u1", "one"))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ItemETag("alice", "def-calendar", "a.ics"); !os.IsPermission(err) {
		t.Errorf("got %v", err)
	}
}
