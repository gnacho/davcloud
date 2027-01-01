package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"davcloud/internal/store"
)

// benchServer serves a calendar of n events, written by hand as an import
// from Radicale would leave them.
func benchServer(b *testing.B, n int) string {
	b.Helper()
	dir := b.TempDir()
	st := store.New(dir)
	if err := st.EnsureUser("alice"); err != nil {
		b.Fatal(err)
	}
	coll := filepath.Join(dir, "collection-root", "alice", "def-calendar")
	for i := range n {
		uid := fmt.Sprintf("old%d", i)
		ics := strings.Replace(testICS, "SUMMARY:", "DESCRIPTION:"+strings.Repeat("x", 600)+"\r\nSUMMARY:", 1)
		ics = strings.Replace(ics, "UID:", "UID:"+uid, 1)
		if err := os.WriteFile(filepath.Join(coll, uid+".ics"), []byte(ics), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	time.Sleep(2100 * time.Millisecond) // items that have just changed are not cached
	srv := httptest.NewServer(newHandler(st, filepath.Join(dir, "missing-ui"), "alice", false, defaultLimits()))
	b.Cleanup(srv.Close)
	return srv.URL + "/caldav/alice/def-calendar/"
}

func BenchmarkCollection(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		url := benchServer(b, n)
		b.Run(fmt.Sprintf("create/%d", n), func(b *testing.B) {
			for i := range b.N {
				uid := fmt.Sprintf("new%d-%d", b.N, i)
				resp, _ := benchDo(b, "PUT", url+uid+".ics", strings.Replace(testICS, "UID:", "UID:"+uid, 1))
				if resp != 201 {
					b.Fatalf("PUT: %d", resp)
				}
			}
		})
		b.Run(fmt.Sprintf("ctag/%d", n), func(b *testing.B) {
			for range b.N {
				if resp, _ := benchDo(b, "PROPFIND", url, `<propfind xmlns="DAV:"><prop><sync-token/></prop></propfind>`); resp != 207 {
					b.Fatalf("PROPFIND: %d", resp)
				}
			}
		})
	}
}

func benchDo(b *testing.B, method, url, body string) (int, string) {
	b.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Depth", "0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		b.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}
