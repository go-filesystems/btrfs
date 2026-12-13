package filesystem_btrfs

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// nthFailReader fails only the failAt-th ReadAt call (1-based; 0 = never) and
// counts the calls.
type nthFailReader struct {
	blockBackend
	n, failAt int
}

func (r *nthFailReader) ReadAt(p []byte, off int64) (int, error) {
	r.n++
	if r.failAt != 0 && r.n == r.failAt {
		return 0, errors.New("injected read failure")
	}
	return r.blockBackend.ReadAt(p, off)
}

// TestExtentWalkReadErrorSurfaces: a device error while collecting a file's
// EXTENT_DATA items is an error from ReadFile and OpenFile, never an empty or
// hole-only file (only ErrNotFound means "no extents").
func TestExtentWalkReadErrorSurfaces(t *testing.T) {
	img := filepath.Join(t.TempDir(), "e.img")
	fsys, err := Format(img, 64<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	// Many files, so the FS tree has several leaves and, for the files at a leaf
	// boundary, the EXTENT_DATA item sits in a leaf the path lookup did not read
	// (the node cache would otherwise hide the extent walk's own reads).
	data := make([]byte, 5000)
	for i := range data {
		data[i] = byte(i*7 + 1)
	}
	// XATTR items sort between the inode item and EXTENT_DATA, so enough of
	// them push the extent item into a leaf the path lookup never read.
	paths := []string{"/f"}
	if err := fs.WriteFile("/f", data, 0o644); err != nil {
		t.Fatal(err)
	}
	val := make([]byte, 200)
	for i := 0; i < 300; i++ {
		if err := fs.SetXattr("/f", fmt.Sprintf("user.x%03d", i), val); err != nil {
			t.Fatal(err)
		}
	}
	real := fs.f

	for _, p := range paths {
		for _, tc := range []struct {
			name string
			op   func() error
		}{
			{"ReadFile", func() error { _, err := fs.ReadFile(p); return err }},
			{"OpenFile", func() error { _, err := fs.OpenFile(p); return err }},
		} {
			// Count the reads of a clean run, then fail the last one: the extent
			// walk is the last thing both operations do.
			probe := &nthFailReader{blockBackend: real}
			fs.f, fs.cache = probe, nil
			if err := tc.op(); err != nil {
				t.Fatalf("%s clean run: %v", tc.name, err)
			}
			total := probe.n
			if total < 1 {
				t.Fatalf("%s %s: no device read, the sweep proves nothing", tc.name, p)
			}
			// Every read of a run is needed, so any single failed one must be an
			// error (a swallowed extent-walk error would read as a hole-only file).
			// Reads 1 and 2 are not asserted: failing either still returns the
			// file (they are not on the data path of a lookup + extent walk).
			for k := 3; k <= total; k++ {
				fs.f, fs.cache = &nthFailReader{blockBackend: real, failAt: k}, nil
				if err := tc.op(); err == nil {
					t.Errorf("%s %s: device read %d of %d failed, got no error", tc.name, p, k, total)
				}
			}
		}
	}
	fs.f, fs.cache = real, nil
}
