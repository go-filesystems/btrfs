package filesystem_btrfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// mirrorAfterWrite formats a 128 MiB image, plants a valid copy of the primary
// superblock at the 64 MiB slot after mutate(copy) and re-signs it, performs
// one write, and returns the planted bytes before and the bytes after.
func mirrorAfterWrite(t *testing.T, totalBytes uint64, mutate func([]byte)) (before, after []byte) {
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
	defer raw.Close()
	const mirrorOff = 0x4000000
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	mutate(buf)
	updateSuperblockCRC(buf)
	if _, err := raw.WriteAt(buf, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if totalBytes != 0 {
		// Shrink the primary's total_bytes so the slot lies outside it.
		p := make([]byte, sbfSize)
		if _, err := raw.ReadAt(p, superblockOffset); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 8; i++ {
			p[sbfTotalBytes+i] = byte(totalBytes >> (8 * i))
		}
		updateSuperblockCRC(p)
		if _, err := raw.WriteAt(p, superblockOffset); err != nil {
			t.Fatal(err)
		}
	}
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/m", []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	after = make([]byte, sbfSize)
	if _, err := raw.ReadAt(after, mirrorOff); err != nil {
		t.Fatal(err)
	}
	return buf, after
}

func TestWriteSuperblock_MirrorOutsideFilesystemUntouched(t *testing.T) {
	before, after := mirrorAfterWrite(t, 32<<20, func([]byte) {})
	if !bytes.Equal(before, after) {
		t.Errorf("a mirror slot past total_bytes was rewritten")
	}
}

func TestWriteSuperblock_ForeignMirrorUntouched(t *testing.T) {
	before, after := mirrorAfterWrite(t, 0, func(b []byte) { b[sbfUUID] ^= 0xFF })
	if !bytes.Equal(before, after) {
		t.Errorf("a mirror with another fsid was rewritten")
	}
}
