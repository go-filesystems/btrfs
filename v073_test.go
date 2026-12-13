package filesystem_btrfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestReserveSuperblockStripes_AllThreeCopies: none of the three superblock
// slots (64 KiB, 64 MiB, 256 GiB) may stay allocatable.
func TestReserveSuperblockStripes_AllThreeCopies(t *testing.T) {
	sm := &spaceManager{nodeSize: 16384, freeExts: []freeExtent{{0, 512 << 30}}}
	sm.reserveSuperblockStripes(16384)
	for _, slot := range []uint64{0x10000, 0x4000000, 0x4000000000} {
		for _, fe := range sm.freeExts {
			if slot < fe.physStart+fe.size && slot+16384 > fe.physStart {
				t.Errorf("superblock slot 0x%x still free in [0x%x,+0x%x)", slot, fe.physStart, fe.size)
			}
		}
	}
	// Neighbours stay free: only the slots are carved out.
	var free uint64
	for _, fe := range sm.freeExts {
		free += fe.size
	}
	if want := uint64(512<<30) - 3*16384; free != want {
		t.Errorf("free bytes = %d, want %d", free, want)
	}
}

func TestWriteRefusal_SimpleQuotaBit16(t *testing.T) {
	if incompatSimpleQuota != 1<<16 {
		t.Fatalf("incompatSimpleQuota = %#x, want 1<<16 (btrfs.h:338)", incompatSimpleQuota)
	}
	sb := &superblock{incompat: 1 << 15}
	if sb.writeRefusal() == nil {
		t.Errorf("unassigned incompat bit 15 must be refused")
	}
}

func rewriteCompatRO(t *testing.T, img string, ro uint64) {
	t.Helper()
	raw, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint64(buf[sbfCompatROFlags:], ro)
	updateSuperblockCRC(buf)
	if _, err := raw.WriteAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
}

func readCompatRO(t *testing.T, img string, off int64) uint64 {
	t.Helper()
	raw, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, off); err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint64(buf[sbfCompatROFlags:])
}

// A commit on a filesystem with a free-space tree must mark it invalid (as the
// kernel does, disk-io.c:2992-2996), on the primary and on the mirror.
func TestWriteSuperblock_ClearsFreeSpaceTreeValid(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 128<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	rewriteCompatRO(t, img, compatROFreeSpaceTree|compatROFreeSpaceTreeValid)
	// Plant a valid mirror at 64 MiB carrying the same flags.
	raw, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, sbfSize)
	if _, err := raw.ReadAt(buf, superblockOffset); err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint64(buf[sbfPhysAddr:], 0x4000000)
	updateSuperblockCRC(buf)
	if _, err := raw.WriteAt(buf, 0x4000000); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/a", []byte("x"), 0o644); err != nil {
		t.Fatalf("write on a free-space-tree filesystem: %v", err)
	}
	fsys.Close()
	for _, off := range []int64{superblockOffset, 0x4000000} {
		if got := readCompatRO(t, img, off); got != compatROFreeSpaceTree {
			t.Errorf("compat_ro at 0x%x = %#x, want %#x", off, got, compatROFreeSpaceTree)
		}
	}
}

// Without a free-space tree the flags are left alone.
func TestWriteSuperblock_NoFreeSpaceTreeUntouched(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 64<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f0.Close()
	rewriteCompatRO(t, img, compatROFreeSpaceTreeValid) // VALID alone: no tree
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/a", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	if got := readCompatRO(t, img, superblockOffset); got != compatROFreeSpaceTreeValid {
		t.Errorf("compat_ro = %#x, want %#x", got, compatROFreeSpaceTreeValid)
	}
}

// One rule for superblock copies: physical, for the read and the write. On a
// layout where a chunk maps LOGICAL 64 MiB elsewhere, the mirror (physical
// 64 MiB) must still be found and refreshed.
func TestWriteSuperblock_MirrorReadIsPhysicalNotLogical(t *testing.T) {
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
	prim := make([]byte, sbfSize)
	if _, err := raw.ReadAt(prim, superblockOffset); err != nil {
		t.Fatal(err)
	}
	const mirrorOff = 0x4000000
	m := append([]byte(nil), prim...)
	binary.LittleEndian.PutUint64(m[sbfPhysAddr:], mirrorOff)
	updateSuperblockCRC(m)
	if _, err := raw.WriteAt(m, mirrorOff); err != nil {
		t.Fatal(err)
	}

	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	// Logical 64 MiB now maps to physical 96 MiB.
	fs.sb.sysChunks = append([]chunkMapping{{
		logStart: mirrorOff, size: 1 << 20, physStart: 0x6000000, localStripeIdx: 0,
		stripes: []chunkStripe{{devID: fs.sb.devID, offset: 0x6000000}},
	}}, fs.sb.sysChunks...)
	if _, ok := fs.rwa.(physReader); !ok {
		t.Fatalf("fs.rwa is %T, expected the device pool", fs.rwa)
	}
	if err := writeSuperblock(fs.rwa, fs.partOffset, fs.sb, fs.sb.rootLogAddr); err != nil {
		t.Fatal(err)
	}
	after := make([]byte, sbfSize)
	if _, err := raw.ReadAt(after, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(after, m) {
		t.Fatalf("the physical mirror was skipped: the read went through the chunk map")
	}
	if g, p := binary.LittleEndian.Uint64(after[sbfGeneration:]), binary.LittleEndian.Uint64(prim[sbfGeneration:]); g != p+1 {
		t.Errorf("mirror generation = %d, want %d", g, p+1)
	}

	// SetLabel follows the same rule.
	if err := fs.SetLabel("phys"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ReadAt(after, mirrorOff); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after[sbfLabel:], []byte("phys")) {
		t.Errorf("SetLabel did not reach the physical mirror")
	}
}

type deadDev struct{}

func (deadDev) ReadAt([]byte, int64) (int, error)      { return 0, os.ErrClosed }
func (deadDev) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }

// An unreadable primary must fail the commit, never write a blind superblock.
func TestWriteSuperblock_PrimaryReadErrorRefused(t *testing.T) {
	err := writeSuperblock(deadDev{}, 0, &superblock{}, 0)
	if err == nil {
		t.Fatal("writeSuperblock succeeded on an unreadable primary")
	}
	if !errors.Is(err, os.ErrClosed) {
		t.Errorf("err = %v, want the device error wrapped", err)
	}
}
