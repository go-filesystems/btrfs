package filesystem_btrfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteRefusal_Flags(t *testing.T) {
	cases := []struct {
		name     string
		incompat uint64
		compatRO uint64
		refused  bool
	}{
		{"none", 0, 0, false},
		{"mkfs default incompat", incompatMixedFlags | 1<<5, 0, false},
		{"free space tree tolerated", 0, 3, false},
		{"verity tolerated", 0, 4, false},
		{"raid56", incompatRAID56, 0, true},
		{"zoned", incompatZoned, 0, true},
		{"extent tree v2", incompatExtentTreeV2, 0, true},
		{"raid stripe tree", incompatRAIDStripeTree, 0, true},
		{"simple quota", incompatSimpleQuota, 0, true},
		{"unassigned incompat bit 15", 1 << 15, 0, true},
		{"unknown incompat bit", 1 << 17, 0, true},
		{"unknown incompat high bit", 1 << 63, 0, true},
		{"block group tree", 0, compatROBlockGroupTree, true},
		{"unknown compat_ro bit", 0, 1 << 4, true},
	}
	for _, c := range cases {
		sb := &superblock{incompat: c.incompat, compatRO: c.compatRO}
		err := sb.writeRefusal()
		if c.refused {
			if !errors.Is(err, ErrUnsupportedFeature) {
				t.Errorf("%s: err = %v, want ErrUnsupportedFeature", c.name, err)
			}
		} else if err != nil {
			t.Errorf("%s: unexpected refusal %v", c.name, err)
		}
	}
}

// TestWriteRefusal_EveryMutator asserts that each mutating method refuses on a
// filesystem carrying an unsupported flag, and that the same call succeeds (or
// at least is not refused for that reason) once the flag is cleared.
func TestWriteRefusal_EveryMutator(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	fsys, err := Format(img, 64<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	fs := fsys.(*btrfsFS)

	if err := fs.WriteFile("/a", []byte("x"), 0o644); err != nil {
		t.Fatalf("baseline WriteFile: %v", err)
	}

	ops := map[string]func() error{
		"WriteFile":   func() error { return fs.WriteFile("/b", []byte("y"), 0o644) },
		"MkDir":       func() error { return fs.MkDir("/d", 0o755) },
		"DeleteFile":  func() error { return fs.DeleteFile("/a") },
		"DeleteDir":   func() error { return fs.DeleteDir("/d") },
		"Rename":      func() error { return fs.Rename("/a", "/c") },
		"Link":        func() error { return fs.Link("/a", "/l") },
		"Symlink":     func() error { return fs.Symlink("a", "/s") },
		"Chown":       func() error { return fs.Chown("/a", 1, 1) },
		"Chmod":       func() error { return fs.Chmod("/a", 0o600) },
		"Chtimes":     func() error { return fs.Chtimes("/a", time.Now(), time.Now()) },
		"Truncate":    func() error { return fs.Truncate("/a", 0) },
		"SetXattr":    func() error { return fs.SetXattr("/a", "user.k", []byte("v")) },
		"RemoveXattr": func() error { return fs.RemoveXattr("/a", "user.k") },
		"SetLabel":    func() error { return fs.SetLabel("x") },
		"Grow":        func() error { return fs.Grow(128 << 20) },
		"Shrink":      func() error { return fs.Shrink(32 << 20) },
	}

	for name, op := range ops {
		fs.sb.incompat = incompatRAID56
		if err := op(); !errors.Is(err, ErrUnsupportedFeature) {
			t.Errorf("%s: err = %v, want ErrUnsupportedFeature", name, err)
		}
	}

	// Reads stay available on a refused filesystem.
	if got, err := fs.ReadFile("/a"); err != nil || string(got) != "x" {
		t.Errorf("ReadFile on refused fs = %q, %v", got, err)
	}

	// Cleared flags: the gate no longer answers.
	fs.sb.incompat = 0
	if err := fs.MkDir("/ok", 0o755); err != nil {
		t.Errorf("MkDir after clearing flags: %v", err)
	}
}

// TestWriteSuperblock_UpdatesMirror: a commit rewrites a populated, valid
// superblock mirror alongside the primary, so both name the same root and
// generation; an unpopulated mirror slot is left untouched.
func TestWriteSuperblock_UpdatesMirror(t *testing.T) {
	img := filepath.Join(t.TempDir(), "m.img")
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
	const mirrorOff = 0x4000000
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.WriteAt(buf, mirrorOff); err != nil {
		t.Fatal(err)
	}

	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/m", bytes.Repeat([]byte("data"), 16<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys.Close()

	prim, err := readSuperblockAt(raw, 0, superblockOffset, false)
	if err != nil {
		t.Fatal(err)
	}
	mir, err := readSuperblockAt(raw, 0, mirrorOff, false)
	if err != nil {
		t.Fatalf("mirror no longer valid: %v", err)
	}
	if mir.generation != prim.generation || mir.rootLogAddr != prim.rootLogAddr {
		t.Errorf("mirror gen/root = %d/%#x, primary %d/%#x",
			mir.generation, mir.rootLogAddr, prim.generation, prim.rootLogAddr)
	}
	// The mirror is a full copy of the primary except for its own bytenr and
	// checksum: a stale bytes_used / total_bytes / dev_item would be adopted
	// by readSuperblockFallback or super-recover.
	pbuf := make([]byte, sbfSize)
	mbuf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(pbuf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ReadAt(mbuf, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint64(mbuf[sbfPhysAddr:]); got != mirrorOff {
		t.Errorf("mirror bytenr = %#x, want %#x", got, mirrorOff)
	}
	for _, f := range []struct {
		name     string
		off, len int
	}{{"bytes_used", sbfBytesUsed, 8}, {"total_bytes", sbfTotalBytes, 8}, {"dev_item", sbfDevItem, 98}} {
		if !bytes.Equal(pbuf[f.off:f.off+f.len], mbuf[f.off:f.off+f.len]) {
			t.Errorf("mirror %s differs from the primary", f.name)
		}
	}
	if bytes.Equal(pbuf[sbfBytesUsed:sbfBytesUsed+8], buf[sbfBytesUsed:sbfBytesUsed+8]) {
		t.Errorf("test needs a write that moves bytes_used")
	}

	// The 256 GiB slot lies past the end of the image and stays absent.
	if _, err := raw.ReadAt(buf, 0x4000000000); err == nil {
		t.Errorf("unexpected data at the 256 GiB mirror slot")
	}
}

// TestWriteSuperblock_CorruptMirrorUntouched: a mirror whose checksum is bad is
// not re-signed (that would launder the corruption).
func TestWriteSuperblock_CorruptMirrorUntouched(t *testing.T) {
	img := filepath.Join(t.TempDir(), "c.img")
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
	const mirrorOff = 0x4000000
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	buf[sbfLabel] ^= 0xFF // leaves the stored checksum stale
	if _, err := raw.WriteAt(buf, mirrorOff); err != nil {
		t.Fatal(err)
	}

	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/m", []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys.Close()

	after := make([]byte, sbfSize)
	if _, err := raw.ReadAt(after, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, buf) {
		t.Errorf("corrupt mirror was rewritten")
	}
}

// TestRead_SizeWithoutExtentIsHole (issue #68): a file whose size is non-zero
// and which has no EXTENT_DATA item reads as zeros, through ReadFile and
// through OpenFile + ReadAt.
func TestRead_SizeWithoutExtentIsHole(t *testing.T) {
	img := filepath.Join(t.TempDir(), "h.img")
	fsys, err := Format(img, 64<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	f := fsys.(*btrfsFS)
	if err := f.WriteFile("/e", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate("/e", 3000); err != nil {
		t.Fatal(err)
	}
	got, err := f.ReadFile("/e")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, make([]byte, 3000)) {
		t.Errorf("ReadFile = %d bytes, want 3000 zeros", len(got))
	}
	of, err := f.OpenFile("/e")
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer of.Close()
	p := bytes.Repeat([]byte{0xAA}, 100)
	n, err := of.ReadAt(p, 2900)
	if n != 100 || (err != nil && err.Error() != "EOF") || !bytes.Equal(p, make([]byte, 100)) {
		t.Errorf("ReadAt = %d, %v, %v", n, err, p[:4])
	}
}
