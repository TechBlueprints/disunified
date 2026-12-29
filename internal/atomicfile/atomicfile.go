// Package atomicfile replaces a small file whole: after a crash or a power
// cut a reader finds the old content or the new, never an empty or cut-off
// file. The state files use it (device.json holds the adopted key, and one
// that does not parse stops its device).
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write replaces path with b, mode perm: a temporary file beside it, synced
// to the disk before it is renamed over path. Without the sync a file system
// may commit the rename before the data (XFS and vfat do) and a power cut
// then leaves an empty file under the real name. One writer per path.
func Write(path string, b []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// The rename itself is durable once the directory is synced. A file
	// system that cannot sync a directory still has a whole file, old or new.
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
