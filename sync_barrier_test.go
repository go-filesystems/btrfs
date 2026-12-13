package filesystem_btrfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failDev wraps a file and fails the failSync-th Sync call (1-based) and/or any
// write at failWriteOff.
type failDev struct {
	*os.File
	syncs       int
	failSync    int
	failWriteAt int64
}

func (d *failDev) Sync() error {
	d.syncs++
	if d.syncs == d.failSync {
		return errors.New("injected sync failure")
	}
	return d.File.Sync()
}

func (d *failDev) WriteAt(p []byte, off int64) (int, error) {
	if d.failWriteAt != 0 && off == d.failWriteAt {
		return 0, errors.New("injected write failure")
	}
	return d.File.WriteAt(p, off)
}

func newFailDev(t *testing.T, populateMirror bool) (*failDev, *superblock, uint64) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "s.img")
	f0, err := Format(img, 128<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	raw, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	if populateMirror {
		buf := make([]byte, sbfSize)
		if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.WriteAt(buf, 0x4000000); err != nil {
			t.Fatal(err)
		}
	}
	sb, err := readSuperblockAt(raw, 0, superblockOffset, false)
	if err != nil {
		t.Fatal(err)
	}
	return &failDev{File: raw}, sb, sb.rootLogAddr
}

// TestWriteSuperblock_SyncFailuresSurface: each of the three barriers reports
// its device error, and the primary superblock is not written when a barrier
// before it fails.
func TestWriteSuperblock_SyncFailuresSurface(t *testing.T) {
	for n, want := range map[int]string{
		1: "sync before superblock",
		2: "sync superblock mirrors",
		3: "sync superblock",
	} {
		dev, sb, root := newFailDev(t, true)
		dev.failSync = n
		before := make([]byte, sbfSize)
		if _, err := dev.File.ReadAt(before, superblockOffset); err != nil {
			t.Fatal(err)
		}
		err := writeSuperblock(dev, 0, sb, root)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("sync #%d: err = %v, want %q", n, err, want)
			continue
		}
		after := make([]byte, sbfSize)
		if _, err := dev.File.ReadAt(after, superblockOffset); err != nil {
			t.Fatal(err)
		}
		if n < 3 && string(after) != string(before) {
			t.Errorf("sync #%d failed but the primary superblock was rewritten", n)
		}
	}
}

// TestWriteSuperblock_MirrorWriteFailureSurfaces: a failing mirror write is an
// error, not a silent skip, and happens before the primary is touched.
func TestWriteSuperblock_MirrorWriteFailureSurfaces(t *testing.T) {
	dev, sb, root := newFailDev(t, true)
	dev.failWriteAt = 0x4000000
	before := make([]byte, sbfSize)
	if _, err := dev.File.ReadAt(before, superblockOffset); err != nil {
		t.Fatal(err)
	}
	err := writeSuperblock(dev, 0, sb, root)
	if err == nil || !strings.Contains(err.Error(), "superblock mirror") {
		t.Fatalf("err = %v, want a mirror write error", err)
	}
	after := make([]byte, sbfSize)
	if _, err := dev.File.ReadAt(after, superblockOffset); err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("primary rewritten after the mirror write failed")
	}
}
