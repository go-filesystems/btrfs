package filesystem_btrfs

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// rangeFailReader fails (with err) every read overlapping [lo, hi).
type rangeFailReader struct {
	r      io.ReaderAt
	lo, hi int64
	err    error
}

func (f rangeFailReader) ReadAt(p []byte, off int64) (int, error) {
	if off < f.hi && off+int64(len(p)) > f.lo {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

// #74: a read failure on any one tree the space manager must reserve is an
// error, never a silently smaller reservation (which would let the allocator
// hand out a live block).
func TestBuildSpaceManager_PerTreeReadErrors(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 8<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f0.WriteFile("/a.txt", []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	sb := fs.sb

	raw, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	// Roots referenced by the ROOT_TREE (other than the three walked first).
	var referenced []uint64
	if err := walkLeaves(raw, 0, sb, sb.rootLogAddr, func(buf []byte, items []leafItem) error {
		for _, it := range items {
			if it.k.typ != typeRootItem {
				continue
			}
			d := it.data(buf)
			if len(d) < rootItemOffBytenr+8 {
				continue
			}
			if b := binary.LittleEndian.Uint64(d[rootItemOffBytenr:]); b != 0 {
				referenced = append(referenced, b)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("device gone")
	targets := map[string]uint64{
		"chunk tree": sb.chunkLogAddr,
		"fs tree":    fs.fsTreeRoot,
	}
	for _, b := range referenced {
		targets["referenced tree"] = b
	}
	if len(referenced) == 0 {
		t.Fatal("fixture has no referenced tree; the test would be vacuous")
	}
	for name, la := range targets {
		phys, err := sb.logToPhys(la)
		if err != nil {
			t.Fatal(err)
		}
		r := rangeFailReader{r: raw, lo: phys, hi: phys + int64(sb.nodeSize), err: sentinel}
		if _, err := buildSpaceManager(r, 0, sb, fs.fsTreeRoot); !errors.Is(err, sentinel) {
			t.Errorf("%s (0x%X): buildSpaceManager = %v, want wrapped sentinel", name, la, err)
		}
	}
	// control: nothing failing builds fine
	if _, err := buildSpaceManager(raw, 0, sb, fs.fsTreeRoot); err != nil {
		t.Fatalf("control: %v", err)
	}
}
