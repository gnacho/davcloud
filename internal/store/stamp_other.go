//go:build !linux

package store

import "os"

// fileStamp is only available on Linux, the platform davcloud is released for.
// Elsewhere every item is read each time.
func fileStamp(os.FileInfo) (stamp, bool) { return stamp{}, false }
