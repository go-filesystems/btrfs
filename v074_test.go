package filesystem_btrfs

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// formatWithFST formats an image and sets compat_ro FREE_SPACE_TREE|VALID.
func formatWithFST(t *testing.T, size int64) string {
	t.Helper()
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, size, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	rewriteCompatRO(t, img, compatROFreeSpaceTree|compatROFreeSpaceTreeValid)
	return img
}

// #79: a resize changes block group lengths, so the free-space tree is stale:
// the superblock must stop claiming it valid (kernel disk-io.c:2992-2996).
func TestGrow_ClearsFreeSpaceTreeValid(t *testing.T) {
	img := formatWithFST(t, 2<<20)
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	if err := fs.Grow(4 << 20); err != nil {
		t.Fatal(err)
	}
	fs.Close()
	if got := readCompatRO(t, img, superblockOffset); got != compatROFreeSpaceTree {
		t.Errorf("compat_ro after Grow = %#x, want %#x", got, compatROFreeSpaceTree)
	}
	if fs.sb.compatRO != compatROFreeSpaceTree {
		t.Errorf("in-memory compatRO = %#x, want %#x", fs.sb.compatRO, compatROFreeSpaceTree)
	}
}

func TestShrink_ClearsFreeSpaceTreeValid(t *testing.T) {
	img := formatWithFST(t, 16<<20)
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	if err := fs.Shrink(12 << 20); err != nil {
		t.Fatal(err)
	}
	fs.Close()
	if got := readCompatRO(t, img, superblockOffset); got != compatROFreeSpaceTree {
		t.Errorf("compat_ro after Shrink = %#x, want %#x", got, compatROFreeSpaceTree)
	}
}

func TestClearFreeSpaceTreeValid_Cases(t *testing.T) {
	cases := []struct {
		in      uint64
		want    uint64
		changed bool
	}{
		{compatROFreeSpaceTree | compatROFreeSpaceTreeValid, compatROFreeSpaceTree, true},
		{compatROFreeSpaceTree, compatROFreeSpaceTree, false},
		{compatROFreeSpaceTreeValid, compatROFreeSpaceTreeValid, false}, // VALID alone: no tree
		{0, 0, false},
	}
	for _, c := range cases {
		buf := make([]byte, sbfSize)
		binary.LittleEndian.PutUint64(buf[sbfCompatROFlags:], c.in)
		if got := clearFreeSpaceTreeValid(buf); got != c.changed {
			t.Errorf("in %#x: changed = %v, want %v", c.in, got, c.changed)
		}
		if got := binary.LittleEndian.Uint64(buf[sbfCompatROFlags:]); got != c.want {
			t.Errorf("in %#x: out %#x, want %#x", c.in, got, c.want)
		}
	}
}

// #80: every primary-superblock read is physical (the write already is). With
// logical 0x10000 remapped elsewhere, a logical read returns foreign bytes.
func TestPrimaryReadsArePhysical(t *testing.T) {
	img := filepath.Join(t.TempDir(), "p.img")
	f0, err := Format(img, 128<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	if err := updateSuperBytesUsed(fs.rwa, fs.partOffset, fs.sb, 777); err != nil {
		t.Fatal(err)
	}
	fs.sb.sysChunks = append([]chunkMapping{{
		logStart: uint64(superblockOffset), size: 0x10000, physStart: 0x6000000, localStripeIdx: 0,
		stripes: []chunkStripe{{devID: fs.sb.devID, offset: 0x6000000}},
	}}, fs.sb.sysChunks...)

	t.Run("readBytesUsed", func(t *testing.T) {
		const want = 777
		rf, err := os.Open(img)
		if err != nil {
			t.Fatal(err)
		}
		defer rf.Close()
		raw := make([]byte, 8)
		if _, err := rf.ReadAt(raw, superblockOffset+int64(sbfBytesUsed)); err != nil {
			t.Fatal(err)
		}
		if binary.LittleEndian.Uint64(raw) != want {
			t.Fatal("fixture bytes_used not on disk")
		}
		got, err := fs.readBytesUsedLocked()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("bytes_used = %d, want %d (a logical read returned foreign bytes)", got, want)
		}
	})
	t.Run("updateSuperBytesUsed", func(t *testing.T) {
		if err := updateSuperBytesUsed(fs.rwa, fs.partOffset, fs.sb, 12345); err != nil {
			t.Fatalf("a logical read returned foreign bytes: %v", err)
		}
		if got, _ := fs.readBytesUsedLocked(); got != 12345 {
			t.Errorf("bytes_used = %d, want 12345", got)
		}
	})
	t.Run("rewriteSysChunkArrayEntry", func(t *testing.T) {
		if err := fs.rewriteSysChunkArrayEntryLocked(1, 1); err != nil {
			t.Fatalf("%v", err)
		}
	})
	t.Run("deleteSysChunkArrayEntry", func(t *testing.T) {
		if err := fs.deleteSysChunkArrayEntryLocked(1); err != nil {
			t.Fatalf("%v", err)
		}
	})
	t.Run("rewriteResizedSuperblock", func(t *testing.T) {
		if err := fs.rewriteResizedSuperblockLocked(fs.sb.totalBytes); err != nil {
			t.Fatalf("%v", err)
		}
	})
}

// #80: SetLabel must not relabel a mirror slot that holds another
// filesystem's superblock.
func TestSetLabel_SkipsForeignMirror(t *testing.T) {
	img := filepath.Join(t.TempDir(), "l.img")
	f0, err := Format(img, 128<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	raw, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	prim := make([]byte, sbfSize)
	if _, err := raw.ReadAt(prim, superblockOffset); err != nil {
		t.Fatal(err)
	}
	const mirrorOff = 0x4000000
	foreign := append([]byte(nil), prim...)
	foreign[sbfUUID] ^= 0xFF
	binary.LittleEndian.PutUint64(foreign[sbfPhysAddr:], mirrorOff)
	updateSuperblockCRC(foreign)
	if _, err := raw.WriteAt(foreign, mirrorOff); err != nil {
		t.Fatal(err)
	}
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.(*btrfsFS).SetLabel("mine"); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	after := make([]byte, sbfSize)
	if _, err := raw.ReadAt(after, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, foreign) {
		t.Errorf("SetLabel rewrote a foreign filesystem's mirror")
	}
	if _, err := raw.ReadAt(after, superblockOffset); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after[sbfLabel:], []byte("mine")) {
		t.Errorf("primary label not updated")
	}
}
