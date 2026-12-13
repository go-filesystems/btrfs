package filesystem_btrfs

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
)

// The primary-superblock reads report a device failure instead of carrying on
// with an empty buffer.
func TestPrimaryReads_DeviceErrorsPropagate(t *testing.T) {
	img := filepath.Join(t.TempDir(), "e.img")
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
	fs.Close() // every later read fails

	// The error must be the READ failure, not the checksum failure a zeroed
	// buffer would give later.
	want := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "read superblock") {
			t.Errorf("%s: %v, want a 'read superblock' error from a closed device", name, err)
		}
	}
	want("updateSuperBytesUsed", updateSuperBytesUsed(fs.rwa, fs.partOffset, fs.sb, 1))
	if _, err = fs.readBytesUsedLocked(); err == nil || !strings.Contains(err.Error(), "file already closed") {
		t.Errorf("readBytesUsedLocked: %v, want the closed-file read error", err)
	}
	want("rewriteSysChunkArrayEntryLocked", fs.rewriteSysChunkArrayEntryLocked(1, 1))
	want("deleteSysChunkArrayEntryLocked", fs.deleteSysChunkArrayEntryLocked(1))
	want("rewriteResizedSuperblockLocked", fs.rewriteResizedSuperblockLocked(fs.sb.totalBytes))
}

func TestPhysRange_PhysicalOverflow(t *testing.T) {
	sb := &superblock{sysChunks: []chunkMapping{
		{logStart: 0, size: 1 << 20, physStart: ^uint64(0) - 5, localStripeIdx: 0},
		{logStart: 1 << 20, size: 1 << 20, physStart: 1 << 62, localStripeIdx: 0},
	}}
	if _, _, err := sb.physRange(0x100, 0x10); err == nil {
		t.Error("wrapping physical address must be an error")
	}
	if _, _, err := sb.physRange(1<<20+0x10, 0x10); err == nil {
		t.Error("physical address beyond 1<<62 must be an error")
	}
}

// #73: remove and overwrite refuse an extent that maps outside its chunk, and
// leave the tree root untouched.
func TestRemoveAndOverwrite_RefuseUnmappedExtent(t *testing.T) {
	const inoNum = uint64(612)
	build := func() (*rwaBuf, *superblock, *spaceManager) {
		sb := &superblock{
			nodeSize:   testNodeSize,
			sectorSize: testNodeSize,
			generation: 1,
			sysChunks:  []chunkMapping{{logStart: 0, size: testImageSize / 2, physStart: 0}},
		}
		imgBuf := &rwaBuf{data: make([]byte, testImageSize)}
		le := binary.LittleEndian
		leaf := makeEmptyLeaf()
		le.PutUint64(leaf[0x30:], testFsPhys)
		ext := make([]byte, extDataRegularSize)
		le.PutUint64(ext[0x00:], 1)
		ext[0x14] = extentDataRegular
		le.PutUint64(ext[0x15:], 0x999000) // unmapped
		le.PutUint64(ext[0x1D:], 4096)
		_ = leafInsertItem(leaf, key{inoNum, typeExtentData, 0}, ext)
		updateNodeCRC(leaf)
		_, _ = imgBuf.WriteAt(leaf, testFsPhys)
		sm := &spaceManager{nodeSize: testNodeSize, freeExts: []freeExtent{{physStart: testImageSize / 4, size: testImageSize / 8}}}
		return imgBuf, sb, sm
	}

	imgBuf, sb, sm := build()
	root := uint64(testFsPhys)
	if err := removeInode(imgBuf, imgBuf, 0, sb, sm, &root, inoNum, 1, "x"); err == nil {
		t.Error("removeInode: want an error for an unmapped extent")
	}
	if root != testFsPhys {
		t.Errorf("removeInode moved the tree root to 0x%X despite the refusal", root)
	}

	imgBuf, sb, sm = build()
	root = testFsPhys
	if err := overwriteFile(imgBuf, imgBuf, 0, sb, sm, &root, inoNum, []byte("new")); err == nil {
		t.Error("overwriteFile: want an error for an unmapped extent")
	}
	if root != testFsPhys {
		t.Errorf("overwriteFile moved the tree root to 0x%X despite the refusal", root)
	}
}
