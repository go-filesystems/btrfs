package filesystem_btrfs

import (
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// failReaderAt fails every read with a sentinel so tests can assert the
// error is propagated rather than swallowed (#74).
type sentinelReaderAt struct{ err error }

func (f sentinelReaderAt) ReadAt([]byte, int64) (int, error) { return 0, f.err }

var _ io.ReaderAt = sentinelReaderAt{}

func TestPhysRange_Cases(t *testing.T) {
	sb := &superblock{sysChunks: []chunkMapping{
		{logStart: 0x1000, size: 0x1000, physStart: 0x5000, localStripeIdx: 0},
		{logStart: 0x10000, size: 0x1000, physStart: 0x9000, localStripeIdx: -1},
	}}
	if p, local, err := sb.physRange(0x1800, 0x100); err != nil || !local || p != 0x5800 {
		t.Fatalf("inside: got (%#x,%v,%v)", p, local, err)
	}
	if _, _, err := sb.physRange(0x9000, 0x10); err == nil {
		t.Fatal("unmapped address must be an error")
	}
	if _, _, err := sb.physRange(0x1F00, 0x200); err == nil {
		t.Fatal("range running past its chunk must be an error")
	}
	if _, _, err := sb.physRange(0x1800, ^uint64(0)); err == nil {
		t.Fatal("overflowing length must be an error")
	}
	if _, local, err := sb.physRange(0x10000, 0x10); err != nil || local {
		t.Fatalf("non-local chunk: local=%v err=%v, want false,nil", local, err)
	}
}

func TestFreeInodeExtents_PastChunkFreesNothing(t *testing.T) {
	const inoNum = uint64(611)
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
	mk := func(disk uint64) []byte {
		b := make([]byte, extDataRegularSize)
		le.PutUint64(b[0x00:], 1)
		b[0x14] = extentDataRegular
		le.PutUint64(b[0x15:], disk)
		le.PutUint64(b[0x1D:], 4096)
		return b
	}
	// first extent valid, second runs past the chunk end
	_ = leafInsertItem(leaf, key{inoNum, typeExtentData, 0}, mk(0x2000))
	_ = leafInsertItem(leaf, key{inoNum, typeExtentData, 4096}, mk(testImageSize/2-2048))
	updateNodeCRC(leaf)
	_, _ = imgBuf.WriteAt(leaf, testFsPhys)

	sm := &spaceManager{nodeSize: testNodeSize}
	if err := freeInodeExtents(imgBuf, 0, sb, sm, testFsPhys, inoNum); err == nil {
		t.Fatal("expected an error for an extent running past its chunk")
	}
	if len(sm.freeExts) != 0 {
		t.Fatalf("freed %d ranges despite the refusal", len(sm.freeExts))
	}
}

func TestReserve_ReadErrorsPropagate(t *testing.T) {
	sentinel := errors.New("device gone")
	sb := buildMinimalSB(testNodeSize, testImageSize)
	r := sentinelReaderAt{err: sentinel}

	if err := walkNodeAddrs(r, 0, sb, 0x0, func(uint64) error { return nil }); !errors.Is(err, sentinel) {
		t.Fatalf("walkNodeAddrs: %v, want wrapped sentinel", err)
	}
	sm := &spaceManager{nodeSize: testNodeSize}
	if err := sm.reserveTreeNodes(r, 0, sb, 0x0); !errors.Is(err, sentinel) {
		t.Fatalf("reserveTreeNodes: %v, want wrapped sentinel", err)
	}
	if err := sm.reserveDataExtents(r, 0, sb, 0x0); !errors.Is(err, sentinel) {
		t.Fatalf("reserveDataExtents: %v, want wrapped sentinel", err)
	}
	if _, err := buildSpaceManager(r, 0, sb, 0x0); !errors.Is(err, sentinel) {
		t.Fatalf("buildSpaceManager: %v, want wrapped sentinel", err)
	}
}
