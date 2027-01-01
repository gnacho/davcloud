package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The ETag and the UID of every item are needed to answer most requests, and
// both come from its content. The cache remembers them for as long as the file
// is the same one, so that only changed items are read again.
//
// The files may be edited from outside, also by tools that keep the size and
// restore the modification time (rsync -t, a restored backup). What gives
// those away is the inode and the change time, which programs cannot set.

// stamp identifies a version of a file. See fileStamp.
type stamp struct {
	ino, dev     uint64
	size         int64
	mtime, ctime int64 // Unix nanoseconds
}

// settled is how old the last change of a file has to be for its stamp to be
// trusted. Two writes within one tick of the file system clock have the same
// stamp, and that tick is up to two seconds in some file systems.
const settled = 2 * time.Second

type cachedItem struct {
	stamp     stamp
	etag, uid string
}

// itemCache is keyed by collection directory and item name. The zero value is
// ready to use.
type itemCache struct {
	mu    sync.RWMutex
	colls map[string]map[string]cachedItem
}

func (c *itemCache) get(dir, name string, st stamp) (cachedItem, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	it, ok := c.colls[dir][name]
	return it, ok && it.stamp == st
}

func (c *itemCache) put(dir, name string, it cachedItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.colls == nil {
		c.colls = map[string]map[string]cachedItem{}
	}
	if c.colls[dir] == nil {
		c.colls[dir] = map[string]cachedItem{}
	}
	c.colls[dir][name] = it
}

// keep forgets the items that are not in names, once they outnumber them.
func (c *itemCache) keep(dir string, names []string) {
	c.mu.RLock()
	n := len(c.colls[dir])
	c.mu.RUnlock()
	if n <= len(names) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	old, kept := c.colls[dir], make(map[string]cachedItem, len(names))
	for _, name := range names {
		if it, ok := old[name]; ok {
			kept[name] = it
		}
	}
	c.colls[dir] = kept
}

func (c *itemCache) drop(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.colls, dir)
}

// ItemETags lists a collection as name -> ETag, together with the names in
// order. Items deleted in the meantime are left out; one that is there but
// cannot be read is an error.
func (s *Store) ItemETags(user, coll string) (names []string, etags map[string]string, err error) {
	dir, err := s.collDir(user, coll)
	if err != nil {
		return nil, nil, err
	}
	all, err := s.ListItems(user, coll)
	if err != nil {
		return nil, nil, err
	}
	names, etags = all[:0], make(map[string]string, len(all))
	for _, n := range all {
		etag, _, err := s.itemInfo(dir, n)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", n, err)
		}
		names, etags[n] = append(names, n), etag
	}
	return names, etags, nil
}

// itemInfo returns the ETag and the UID of an item of the collection at dir,
// reading it only if it changed since the last time.
func (s *Store) itemInfo(dir, name string) (etag, uid string, err error) {
	// The clock and the stamp are read before the content: a write in between
	// leaves an entry that no longer matches the file.
	now := time.Now()
	fi, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return "", "", err
	}
	st, ok := fileStamp(fi)
	if ok {
		if it, hit := s.items.get(dir, name, st); hit {
			return it.etag, it.uid, nil
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", "", err
	}
	etag, uid = ETag(raw), ObjectUID(raw)
	if ok && now.Sub(time.Unix(0, max(st.mtime, st.ctime))) > settled {
		s.items.put(dir, name, cachedItem{stamp: st, etag: etag, uid: uid})
	}
	return etag, uid, nil
}
