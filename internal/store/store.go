// Package store implements a filesystem backend with the Radicale
// "multifilesystem" layout:
//
//	<root>/collection-root/<user>/<collection>/.Radicale.props
//	<root>/collection-root/<user>/<collection>/<item>.ics|vcf
//
// Because the layout is identical, the existing radicale-data volume can be
// mounted here and all data shows up unchanged.
//
// All writes go through WriteFileAtomic (temp file + rename in the same
// directory) so a reader never observes a partially written item: DAVx⁵ and
// other clients sync collections in parallel and a torn write would corrupt
// the item.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// PropsFile is the per-collection metadata file used by Radicale.
const PropsFile = ".Radicale.props"

// Well known property keys in a .Radicale.props file. Radicale stores client
// properties with a short prefix (D:, C:, CR:, ICAL:...) and davcloud keeps
// exactly that shape, so a volume is interchangeable both ways.
const (
	PropTag         = "tag"
	PropDisplayName = "D:displayname"
	PropComponents  = "C:supported-calendar-component-set"
)

// Collection is the metadata of a collection, serialized as the JSON of
// .Radicale.props. The fixed fields are the keys davcloud itself relies on;
// Extra holds arbitrary client properties (set via PROPPATCH, e.g.
// "ICAL:calendar-color"), keyed exactly as they appear in the file.
type Collection struct {
	ID          string            `json:"-"`
	Tag         string            // VCALENDAR | VADDRESSBOOK
	DisplayName string            // "D:displayname"
	Components  []string          // "C:supported-calendar-component-set"
	Extra       map[string]string // other client properties
}

// MarshalJSON writes the flat JSON Radicale uses: the fixed fields as their
// well known keys plus every extra property. The supported-calendar-component
// set is written as the comma separated string Radicale writes (verified
// against a real deployment), not as a JSON array, so both sides can read
// each other's files.
func (c Collection) MarshalJSON() ([]byte, error) {
	m := map[string]any{PropTag: c.Tag, PropDisplayName: c.DisplayName}
	if len(c.Components) > 0 {
		m[PropComponents] = strings.Join(c.Components, ",")
	}
	for k, v := range c.Extra {
		if k == PropTag || k == PropDisplayName || k == PropComponents {
			continue
		}
		m[k] = v
	}
	return json.MarshalIndent(m, "", "  ")
}

// UnmarshalJSON reads the flat JSON, tolerating unknown keys and shapes: any
// non string value in an extra key is ignored instead of failing the read.
// The component set is accepted both as Radicale's comma separated string and
// as the JSON array davcloud used to write.
func (c *Collection) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*c = Collection{ID: c.ID, Extra: map[string]string{}}
	for k, v := range m {
		switch k {
		case PropTag:
			_ = json.Unmarshal(v, &c.Tag)
		case PropDisplayName:
			_ = json.Unmarshal(v, &c.DisplayName)
		case PropComponents:
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
				c.Components = splitComponentSet(s)
			} else {
				_ = json.Unmarshal(v, &c.Components)
			}
		default:
			var str string
			if err := json.Unmarshal(v, &str); err == nil {
				c.Extra[k] = str
			}
		}
	}
	return nil
}

// splitComponentSet parses "VEVENT,VTODO" tolerating spaces, empty entries
// and the JSON-ish forms Radicale has written over the years.
func splitComponentSet(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// Prop returns a client property by its file key (e.g. "ICAL:calendar-color").
func (c Collection) Prop(key string) (string, bool) {
	v, ok := c.Extra[key]
	return v, ok
}

// Store is a root directory containing the Radicale collection tree.
type Store struct {
	Root string

	// locks serialises the read-check-write sequences on one collection
	// (conditional PUT/DELETE, PROPPATCH). Without them two clients could
	// both pass If-Match or If-None-Match: * and the second write silently
	// replaced the first. Striped by collection, so the set stays fixed in
	// size whatever the number of users.
	locks [64]sync.Mutex

	items itemCache
}

// LockCollection takes the lock of a collection and returns its unlock. It
// only serialises requests inside this process: like Radicale, the data
// directory must be served by one server at a time.
func (s *Store) LockCollection(user, coll string) func() {
	m := &s.locks[s.stripe(user, coll)]
	m.Lock()
	return m.Unlock
}

// LockTwoCollections is LockCollection for a pair, which may be the same one.
// The stripes are taken in order, and once when both collections share it:
// two calls to LockCollection would block forever in that case.
func (s *Store) LockTwoCollections(user, a, b string) func() {
	i, j := s.stripe(user, a), s.stripe(user, b)
	if i > j {
		i, j = j, i
	}
	s.locks[i].Lock()
	if i == j {
		return s.locks[i].Unlock
	}
	s.locks[j].Lock()
	return func() {
		s.locks[j].Unlock()
		s.locks[i].Unlock()
	}
}

func (s *Store) stripe(user, coll string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(user))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(coll))
	return h.Sum32() % uint32(len(s.locks))
}

// New creates a Store, ensuring the root exists.
func New(root string) *Store {
	_ = os.MkdirAll(filepath.Join(root, "collection-root"), 0o755)
	return &Store{Root: root}
}

func cleanSeg(s string) (string, error) {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
		return "", fmt.Errorf("store: invalid path segment %q", s)
	}
	return s, nil
}

// cleanName is cleanSeg plus the rule that keeps server-managed files out of
// the reach of clients: names with a leading dot (the ".Radicale.props"
// metadata file of every collection and the ".tmp-*" files used by atomic
// writes) and names with a trailing tilde are reserved. Radicale applies the
// same rule through pathutils.is_safe_filesystem_path_component before it
// touches the filesystem, which is what stops a client from deleting or
// overwriting a collection's own metadata.
func cleanName(s string) (string, error) {
	if _, err := cleanSeg(s); err != nil {
		return "", err
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, "~") {
		return "", fmt.Errorf("store: reserved path segment %q", s)
	}
	return s, nil
}

// ValidName reports whether name is usable as a collection or object name on
// the wire.
func ValidName(name string) bool {
	_, err := cleanName(name)
	return err == nil
}

func (s *Store) userDir(user string) (string, error) {
	u, err := cleanSeg(user)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.Root, "collection-root", u), nil
}

// WriteFileAtomic writes data to path without ever exposing a partial file:
// it writes to a temp file in the same directory, fsyncs it, and renames it
// over the destination (rename is atomic within a filesystem).
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp) // no-op after a successful rename
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	tmp = ""
	// Best effort: make the rename itself durable. A failure here does not
	// invalidate the write, so it is not reported to the client.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// EnsureUser creates the user directory plus the default collections,
// mirroring Radicale's predefined_collections. It is idempotent.
func (s *Store) EnsureUser(user string) error {
	dir, err := s.userDir(user)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defaults := []Collection{
		{ID: "def-calendar", Tag: "VCALENDAR", DisplayName: "Personal Calendar", Components: []string{"VEVENT", "VTODO", "VJOURNAL"}},
		{ID: "def-addressbook", Tag: "VADDRESSBOOK", DisplayName: "Personal Address Book"},
	}
	for _, c := range defaults {
		p := filepath.Join(dir, c.ID)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := s.createCollectionDir(dir, c); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
	}
	return nil
}

// createCollectionDir creates the directory of collection c under the user
// directory dir with its props already inside, in one atomic step: the props
// are written in a hidden temporary directory that is then renamed into place.
// A collection directory therefore never exists without its props. Before,
// the first requests of a new user (clients sync several collections in
// parallel) could see the default collection's directory before its props
// were written and fail with 404/409. Returns os.ErrExist if the collection
// already exists.
func (s *Store) createCollectionDir(dir string, c Collection) error {
	p := filepath.Join(dir, c.ID)
	tmp, err := os.MkdirTemp(dir, ".tmp-coll-*")
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	if err := s.writeProps(tmp, c); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	if _, err := os.Stat(p); err == nil {
		_ = os.RemoveAll(tmp)
		return os.ErrExist
	}
	// rename(2) onto an existing non-empty directory fails, so a concurrent
	// creator that got there first wins and this one reports ErrExist.
	if err := os.Rename(tmp, p); err != nil {
		_ = os.RemoveAll(tmp)
		if _, statErr := os.Stat(filepath.Join(p, PropsFile)); statErr == nil {
			return os.ErrExist
		}
		return err
	}
	return nil
}

func (s *Store) writeProps(dir string, c Collection) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, PropsFile), b, 0o644)
}

func (s *Store) readCollection(dir, id string) (Collection, error) {
	b, err := os.ReadFile(filepath.Join(dir, PropsFile))
	if err != nil {
		return Collection{}, err
	}
	var c Collection
	if err := json.Unmarshal(b, &c); err != nil {
		return Collection{}, err
	}
	c.ID = id
	return c, nil
}

// ListCollections returns all collections of a user (any tag).
func (s *Store) ListCollections(user string) ([]Collection, error) {
	dir, err := s.userDir(user)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Collection
	for _, e := range entries {
		// Reserved names (the .tmp-coll-* directories of a collection being
		// created) are not collections.
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		c, err := s.readCollection(filepath.Join(dir, e.Name()), e.Name())
		if err != nil {
			continue // skip collections without props
		}
		out = append(out, c)
	}
	return out, nil
}

// GetCollection returns one collection by id.
func (s *Store) GetCollection(user, id string) (Collection, error) {
	if _, err := cleanName(id); err != nil {
		return Collection{}, err
	}
	dir, err := s.userDir(user)
	if err != nil {
		return Collection{}, err
	}
	return s.readCollection(filepath.Join(dir, id), id)
}

// CreateCollection creates a collection directory with props.
func (s *Store) CreateCollection(user string, c Collection) error {
	if _, err := cleanName(c.ID); err != nil {
		return err
	}
	dir, err := s.userDir(user)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Atomic: two concurrent MKCALENDARs of the same name used to both
	// succeed, the second overwriting the first one's props.
	return s.createCollectionDir(dir, c)
}

// DeleteCollection removes a collection directory entirely.
func (s *Store) DeleteCollection(user, id string) error {
	if _, err := cleanName(id); err != nil {
		return err
	}
	dir, err := s.userDir(user)
	if err != nil {
		return err
	}
	defer s.items.drop(filepath.Join(dir, id))
	return os.RemoveAll(filepath.Join(dir, id))
}

// UpdateCollectionProps applies a PROPPATCH to a collection: it sets the keys
// of set (file keys, e.g. "D:displayname") and deletes the keys of remove.
// Fixed keys are applied to their struct fields, everything else to Extra.
// The write is atomic (same mechanism as items).
func (s *Store) UpdateCollectionProps(user, id string, set map[string]string, remove []string) error {
	if _, err := cleanName(id); err != nil {
		return err
	}
	dir, err := s.userDir(user)
	if err != nil {
		return err
	}
	collDir := filepath.Join(dir, id)
	c, err := s.readCollection(collDir, id)
	if err != nil {
		return err
	}
	if c.Extra == nil {
		c.Extra = map[string]string{}
	}
	apply := func(key, value string) {
		switch key {
		case PropTag:
			c.Tag = value
		case PropDisplayName:
			c.DisplayName = value
		default:
			c.Extra[key] = value
		}
	}
	for k, v := range set {
		apply(k, v)
	}
	for _, k := range remove {
		switch k {
		case PropTag:
			c.Tag = ""
		case PropDisplayName:
			c.DisplayName = ""
		default:
			delete(c.Extra, k)
		}
	}
	return s.writeProps(collDir, c)
}

func (s *Store) collDir(user, coll string) (string, error) {
	if _, err := cleanName(coll); err != nil {
		return "", err
	}
	dir, err := s.userDir(user)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, coll), nil
}

// ListItems returns item file names of a collection.
func (s *Store) ListItems(user, coll string) ([]string, error) {
	dir, err := s.collDir(user, coll)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		out = append(out, e.Name())
	}
	s.items.keep(dir, out)
	return out, nil
}

// ReadItem returns the raw content of an item.
func (s *Store) ReadItem(user, coll, name string) ([]byte, error) {
	if _, err := cleanName(name); err != nil {
		return nil, err
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, name))
}

// ItemETag returns the ETag of an existing item, or os.ErrNotExist if the item
// does not exist. It is the basis for honouring If-Match / If-None-Match.
func (s *Store) ItemETag(user, coll, name string) (string, error) {
	if _, err := cleanName(name); err != nil {
		return "", err
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return "", err
	}
	etag, _, err := s.itemInfo(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return "", os.ErrNotExist
	}
	return etag, err
}

// WriteItem writes an item atomically and returns its new ETag (sha256).
func (s *Store) WriteItem(user, coll, name string, data []byte) (string, error) {
	if _, err := cleanName(name); err != nil {
		return "", err
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", os.ErrNotExist
	}
	if err := WriteFileAtomic(filepath.Join(dir, name), data, 0o644); err != nil {
		return "", err
	}
	return ETag(data), nil
}

// DeleteItem removes an item. Returns os.ErrNotExist if missing.
func (s *Store) DeleteItem(user, coll, name string) error {
	if _, err := cleanName(name); err != nil {
		return err
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return err
	}
	return os.Remove(filepath.Join(dir, name))
}

// MoveItem moves an item to another collection of the user, or renames it. An
// item already at the destination is replaced. Callers hold both locks.
func (s *Store) MoveItem(user, coll, name, toColl, toName string) error {
	for _, n := range []string{name, toName} {
		if _, err := cleanName(n); err != nil {
			return err
		}
	}
	from, err := s.collDir(user, coll)
	if err != nil {
		return err
	}
	to, err := s.collDir(user, toColl)
	if err != nil {
		return err
	}
	return os.Rename(filepath.Join(from, name), filepath.Join(to, toName))
}

// ItemModTime returns the modification time of an item.
func (s *Store) ItemModTime(user, coll, name string) (time.Time, error) {
	if _, err := cleanName(name); err != nil {
		return time.Time{}, err
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return time.Time{}, err
	}
	fi, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

// ETag computes a strong ETag for raw content. The value is deliberately
// unquoted: the DAV layer quotes it when presenting it (as an ETag header or a
// getetag element value), and the library preconditions compare against the
// unquoted form. Quoting it here as well would produce "\"hex\"" on the wire.
func ETag(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// QuotedETag is the wire representation of the ETag of data: an HTTP
// quoted-string, which is also what a getetag property value must be.
func QuotedETag(data []byte) string { return QuoteETag(ETag(data)) }

// QuoteETag quotes an already computed ETag.
func QuoteETag(etag string) string { return `"` + etag + `"` }

// ---------------------------------------------------------------------------
// sync-collection history
// ---------------------------------------------------------------------------

// SyncDir is the per-collection directory holding the snapshots behind the
// sync tokens. Its leading dot keeps it out of reach of clients (cleanName)
// and out of Radicale's view: Radicale skips dot entries the same way, so a
// rollback simply ignores it.
const SyncDir = ".davcloud-sync"

const (
	// syncKeep bounds the snapshots kept per collection; syncMaxAge drops
	// older ones (Radicale's max_sync_token_age defaults to 30 days). A
	// client holding a pruned token gets 403 valid-sync-token and resyncs.
	syncKeep   = 100
	syncMaxAge = 30 * 24 * time.Hour
)

// validSyncName reports whether name is a token name this store issues (a
// lowercase sha256 hex digest), so a client token never becomes a path.
func validSyncName(name string) bool {
	if len(name) != sha256.Size*2 {
		return false
	}
	for _, r := range name {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// SaveSyncState records the item listing (name -> ETag) that a sync token
// names, so a later sync-collection with that token can report exactly what
// changed and what was deleted since. It is a no-op when the snapshot already
// exists.
func (s *Store) SaveSyncState(user, coll, token string, state map[string]string) error {
	if !validSyncName(token) {
		return fmt.Errorf("store: invalid sync token %q", token)
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return err
	}
	sdir := filepath.Join(dir, SyncDir)
	p := filepath.Join(sdir, token)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(p, b, 0o644); err != nil {
		return err
	}
	pruneSyncDir(sdir)
	return nil
}

// LoadSyncState returns the listing a token named, or os.ErrNotExist when the
// token was never issued here or has been pruned.
func (s *Store) LoadSyncState(user, coll, token string) (map[string]string, error) {
	if !validSyncName(token) {
		return nil, os.ErrNotExist
	}
	dir, err := s.collDir(user, coll)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, SyncDir, token))
	if err != nil {
		return nil, err
	}
	state := map[string]string{}
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, err
	}
	return state, nil
}

// pruneSyncDir drops snapshots older than syncMaxAge and keeps at most
// syncKeep of the newest ones. Best effort: errors are ignored.
func pruneSyncDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type snap struct {
		name string
		mod  time.Time
	}
	var snaps []snap
	cutoff := time.Now().Add(-syncMaxAge)
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		snaps = append(snaps, snap{e.Name(), info.ModTime()})
	}
	if len(snaps) <= syncKeep {
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].mod.After(snaps[j].mod) })
	for _, sn := range snaps[syncKeep:] {
		_ = os.Remove(filepath.Join(dir, sn.name))
	}
}

// ObjectUID returns the UID of a stored calendar object or vCard without a full
// parse: the first UID property of the first component at the depth where the
// object lives (inside VCALENDAR for iCalendar, at the top for vCard). Nested
// components such as VALARM, which may carry their own UID (RFC 9074), and
// VTIMEZONE are skipped. Folded lines are unfolded first.
func ObjectUID(raw []byte) string {
	text := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(raw))
	depth, want := 0, 1 // vCard: UID at the top level
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		name, value, ok := cutProperty(line)
		if !ok {
			continue
		}
		if i := strings.IndexByte(name, ';'); i >= 0 {
			name = name[:i]
		}
		switch strings.ToUpper(name) {
		case "BEGIN":
			depth++
			if depth == 1 && strings.EqualFold(strings.TrimSpace(value), "VCALENDAR") {
				// iCalendar: the object's UID is in VCALENDAR > VEVENT|VTODO|...
				// (a VCALENDAR-level UID, RFC 7986, is not the object's).
				want = 2
			}
		case "END":
			depth--
		case "UID":
			if depth == want {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

// cutProperty splits a content line at the colon that ends the parameters. A
// quoted parameter value may hold colons of its own.
func cutProperty(line string) (name, value string, ok bool) {
	quoted := false
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '"':
			quoted = !quoted
		case line[i] == ':' && !quoted:
			return line[:i], line[i+1:], true
		}
	}
	return "", "", false
}

// FindUID returns the name of the item of a collection whose UID is uid, or ""
// if there is none. It checks every item: callers hold the collection lock and
// use it only when a new item is created (Radicale's has_uid does the same).
// Items that cannot be read are skipped: one of them must not block every new
// object.
func (s *Store) FindUID(user, coll, uid string) (string, error) {
	dir, err := s.collDir(user, coll)
	if err != nil {
		return "", err
	}
	names, err := s.ListItems(user, coll)
	if err != nil {
		return "", err
	}
	for _, n := range names {
		_, got, err := s.itemInfo(dir, n)
		if err != nil {
			continue
		}
		if got == uid {
			return n, nil
		}
	}
	return "", nil
}
