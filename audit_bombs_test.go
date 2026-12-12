package filesystem_btrfs

// Regression tests for the 2026-12-11 security audit (btrfs findings H2, H3,
// M10, L1, L2). Each hostile image is a few KiB to a few hundred KiB; the test
// asserts a REFUSAL and bounds the heap, instead of allocating gigabytes.

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"testing"

	"github.com/go-volumes/safeio"
)

// H2: CHUNK_ITEMs declaring num_stripes=0xFFFF in a 80+32 byte item.
func TestAudit_ChunkStripeCountBeyondItemRefused(t *testing.T) {
	const (
		imgSize  = 8 << 20
		rootPhys = 1 << 20
		leaves   = 16
	)
	le := binary.LittleEndian
	img := make([]byte, imgSize)
	sb := buildMinimalSB(testNodeSize, imgSize)
	sb.chunkLogAddr = rootPhys

	root := img[rootPhys : rootPhys+testNodeSize]
	le.PutUint64(root[0x30:], rootPhys)
	le.PutUint64(root[0x50:], 1)
	le.PutUint32(root[0x60:], leaves)
	root[0x64] = 1

	for l := 0; l < leaves; l++ {
		leafPhys := uint64(rootPhys + (l+1)*testNodeSize)
		leaf := makeEmptyLeaf()
		le.PutUint64(leaf[0x30:], leafPhys)
		for i := 0; ; i++ {
			d := make([]byte, chunkHeaderSize+chunkStripeSize)
			le.PutUint64(d[chunkSize:], 1)
			le.PutUint16(d[chunkNumStripes:], 0xFFFF)
			k := key{256, 0xE4, 1<<40 + uint64(l)<<20 + uint64(i)}
			if err := leafInsertItem(leaf, k, d); err != nil {
				break
			}
		}
		updateNodeCRC(leaf)
		copy(img[leafPhys:], leaf)
		off := nodeHdrSize + l*keyPtrSize
		le.PutUint64(root[off:], 256)
		root[off+8] = 0xE4
		le.PutUint64(root[off+9:], 1<<40+uint64(l)<<20)
		le.PutUint64(root[off+17:], leafPhys)
		le.PutUint64(root[off+25:], 1)
	}
	updateNodeCRC(root)

	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	err := loadChunkTree(&rwaBuf{data: img}, 0, sb)
	runtime.GC()
	runtime.ReadMemStats(&b)
	if !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Fatalf("loadChunkTree = %v, want ErrOutOfBounds", err)
	}
	if retained := int64(b.HeapAlloc) - int64(a.HeapAlloc); retained > 16<<20 {
		t.Errorf("%d bytes retained after refusing the chunk items", retained)
	}
}

// The chunk map is capped: with maxChunks mappings already loaded, one more
// distinct chunk is refused.
func TestAudit_ChunkCountCapped(t *testing.T) {
	const rootPhys = 1 << 20
	le := binary.LittleEndian
	img := make([]byte, 4<<20)
	sb := buildMinimalSB(testNodeSize, uint64(len(img)))
	sb.chunkLogAddr = rootPhys
	leaf := makeEmptyLeaf()
	le.PutUint64(leaf[0x30:], rootPhys)
	d := make([]byte, chunkHeaderSize+chunkStripeSize)
	le.PutUint64(d[chunkSize:], 1<<20)
	le.PutUint16(d[chunkNumStripes:], 1)
	if err := leafInsertItem(leaf, key{256, 0xE4, 1 << 40}, d); err != nil {
		t.Fatal(err)
	}
	updateNodeCRC(leaf)
	copy(img[rootPhys:], leaf)

	// Keep the minimal SB's mapping (the tree must stay readable) and pad.
	for len(sb.sysChunks) < maxChunks {
		sb.sysChunks = append(sb.sysChunks, chunkMapping{logStart: 1<<50 + uint64(len(sb.sysChunks)), size: 1})
	}
	err := loadChunkTree(&rwaBuf{data: img}, 0, sb)
	if !errors.Is(err, safeio.ErrLoopLimit) {
		t.Fatalf("loadChunkTree = %v, want ErrLoopLimit", err)
	}
	if len(sb.sysChunks) != maxChunks {
		t.Errorf("chunk map grew to %d", len(sb.sysChunks))
	}
}

// parseAllStripes allocates from the bytes present, not from num_stripes.
func TestAudit_ParseAllStripesBoundedByBuffer(t *testing.T) {
	d := make([]byte, chunkHeaderSize+chunkStripeSize)
	got := allocDelta(func() {
		if s := parseAllStripes(binary.LittleEndian, d, 0xFFFF); len(s) != 1 {
			t.Errorf("got %d stripes, want 1", len(s))
		}
	})
	if got > 4096 {
		t.Errorf("allocated %d bytes for a 1-stripe item", got)
	}
}

// sys_chunk_array: an item whose stripes run past the array is refused.
func TestAudit_SysChunkArrayStripesPastEnd(t *testing.T) {
	data := make([]byte, keySize+chunkHeaderSize+chunkStripeSize)
	data[8] = 0xE4
	binary.LittleEndian.PutUint16(data[keySize+chunkNumStripes:], 0xFFFF)
	if _, err := parseSysChunkArray(binary.LittleEndian, data, 1); err == nil {
		t.Fatal("expected a truncation error")
	}
}

// H3: compressed extents declaring a disk_num_bytes far above 128 KiB.
func TestAudit_CompressedDiskNumBytesRefused(t *testing.T) {
	const (
		imgSize   = 128 << 20
		payload   = 4 << 20
		diskBytes = 64 << 20
		inoNum    = uint64(700)
	)
	var zb bytes.Buffer
	zw := zlib.NewWriter(&zb)
	zw.Write([]byte{'A'})
	zw.Close()

	le := binary.LittleEndian
	img := &rwaBuf{data: make([]byte, imgSize)}
	sb := buildMinimalSB(testNodeSize, imgSize)
	leaf := makeEmptyLeaf()
	le.PutUint64(leaf[0x30:], testFsPhys)
	n := 0
	for ; ; n++ {
		ext := encodeRegularExtentData(payload, diskBytes, 1, 0, 1, 1, compressionZlib)
		if err := leafInsertItem(leaf, key{inoNum, typeExtentData, uint64(n) * 4096}, ext); err != nil {
			break
		}
	}
	fileSize := uint64(n) * 4096
	updateNodeCRC(leaf)
	copy(img.data[testFsPhys:], leaf)
	copy(img.data[payload:], zb.Bytes())

	cr := &countingReader{r: img}
	var err error
	alloc := allocDelta(func() {
		_, err = readFileData(cr, 0, sb, testFsPhys, &inodeItem{num: inoNum, size: fileSize, mode: 0x8000})
	})
	if err == nil {
		t.Fatal("expected the oversized compressed extent to be refused")
	}
	if cr.n > 16*int64(fileSize) || alloc > 64<<20 {
		t.Errorf("read %d device bytes, allocated %d, for a %d-byte file", cr.n, alloc, fileSize)
	}
}

func TestAudit_GetCompressedCap(t *testing.T) {
	if _, _, err := getCompressed(maxCompressedDiskBytes+1, 1<<40); !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Fatalf("err = %v", err)
	}
	if _, rel, err := getCompressed(maxCompressedDiskBytes, 1<<40); err != nil {
		t.Fatal(err)
	} else {
		rel()
	}
}

// M10: dataOff+dataSize must not wrap on a 32-bit int.
func TestAudit_LeafItemDataNoWrap(t *testing.T) {
	buf := make([]byte, 4096)
	for _, it := range []leafItem{
		{dataOff: math.MaxUint32, dataSize: 16},
		{dataOff: 16, dataSize: math.MaxUint32},
		{dataOff: math.MaxInt32, dataSize: math.MaxInt32},
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%+v panicked: %v", it, r)
				}
			}()
			if it.data(buf) != nil {
				t.Errorf("%+v returned data", it)
			}
		}()
	}
	// The boundary: ending exactly at the buffer is valid, one past is not.
	if got := (leafItem{dataOff: uint32(len(buf) - nodeHdrSize - 8), dataSize: 8}).data(buf); len(got) != 8 {
		t.Errorf("item ending at the buffer: len %d", len(got))
	}
	if got := (leafItem{dataOff: uint32(len(buf) - nodeHdrSize - 7), dataSize: 8}).data(buf); got != nil {
		t.Errorf("item one byte past the buffer returned data")
	}
	if got := (leafItem{dataOff: 0, dataSize: 8}).data(buf); len(got) != 8 {
		t.Errorf("valid item len %d", len(got))
	}
}

// L1: stripe offset arithmetic never wraps into a different place.
func TestAudit_StripeOffsetOverflow(t *testing.T) {
	if _, err := stripeOffset(0, math.MaxUint64-1, 10); err == nil {
		t.Error("uint64 wrap accepted")
	}
	if _, err := stripeOffset(1<<20, math.MaxInt64-5, 4); err == nil {
		t.Error("int64 overflow accepted")
	}
	if _, err := stripeOffset(0, 1<<63, 0); err == nil {
		t.Error("negative offset accepted")
	}
	if off, err := stripeOffset(100, 10, 5); err != nil || off != 115 {
		t.Errorf("off=%d err=%v", off, err)
	}
}

func TestAudit_RowOffsetOverflow(t *testing.T) {
	if _, err := rowStripeOffset(0, 0, math.MaxInt64/btrfsStripeLen+1, btrfsStripeLen, 0); !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Errorf("overflowing row accepted: %v", err)
	}
	// A product that wraps uint64 to a small value (2^30 * 2^40 = 2^70 = 0).
	if _, err := rowStripeOffset(0, 0, 1<<30, 1<<40, 7); !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Errorf("wrapping row product accepted: %v", err)
	}
	if off, err := rowStripeOffset(0, 0, math.MaxInt64/btrfsStripeLen, btrfsStripeLen, 5); err != nil || off != math.MaxInt64/btrfsStripeLen*btrfsStripeLen+5 {
		t.Errorf("largest row: off=%d err=%v", off, err)
	}
}

// L1: a chunk item whose stripe offset overflows int64 is refused by every
// read path, without any device read at the wrapped offset.
func TestAudit_PoolStripeOffsetOverflowRefused(t *testing.T) {
	for _, profile := range []uint64{0, blockGroupRAID1, blockGroupRAID0, blockGroupRAID10, blockGroupRAID5} {
		pool, dev := stripedPool(profile, btrfsStripeLen)
		for i := range pool.sb.sysChunks[0].stripes {
			pool.sb.sysChunks[0].stripes[i].offset = math.MaxInt64 - 100
		}
		buf := make([]byte, 4096)
		_, err := pool.ReadAt(buf, 1<<17+8192)
		if !errors.Is(err, safeio.ErrOutOfBounds) {
			t.Errorf("profile %#x: err = %v, want ErrOutOfBounds", profile, err)
		}
		if dev.calls != 0 {
			t.Errorf("profile %#x: %d device reads at a wrapped offset", profile, dev.calls)
		}
	}
}

// L2: a wrapping reservation removes up to the top instead of nothing.
func TestAudit_SpaceRemoveWrap(t *testing.T) {
	sm := &spaceManager{freeExts: []freeExtent{{physStart: 1 << 20, size: 1 << 20}}}
	sm.remove(1<<20+4096, math.MaxUint64-8192)
	for _, fe := range sm.freeExts {
		if fe.physStart+fe.size > 1<<20+4096 {
			t.Errorf("free extent %+v survives a wrapping reservation", fe)
		}
	}
}

// FuzzChunkItem parses arbitrary bytes as a sys_chunk_array and as a chunk
// item: it must not panic, and the allocation must stay proportional to the
// input (a num_stripes field larger than the item buys nothing).
func FuzzChunkItem(f *testing.F) {
	item := make([]byte, keySize+chunkHeaderSize+chunkStripeSize)
	item[8] = 0xE4
	binary.LittleEndian.PutUint16(item[keySize+chunkNumStripes:], 1)
	f.Add(item, uint16(1), uint64(1))
	binary.LittleEndian.PutUint16(item[keySize+chunkNumStripes:], 0xFFFF)
	f.Add(item, uint16(0xFFFF), uint64(0))
	f.Fuzz(func(t *testing.T, data []byte, n uint16, dev uint64) {
		got := allocDelta(func() {
			_, _ = parseSysChunkArray(binary.LittleEndian, data, dev)
			_ = parseAllStripes(binary.LittleEndian, data, n)
		})
		if got > fuzzAllocBudget(len(data)) {
			t.Fatalf("allocated %d bytes for %d input bytes", got, len(data))
		}
	})
}

// FuzzSpaceRemove drives the writer's free-list arithmetic with arbitrary
// extents: it must not panic and must never grow the free space.
func FuzzSpaceRemove(f *testing.F) {
	f.Add(uint64(0), uint64(4096), uint64(1<<20), uint64(4096))
	f.Add(uint64(1<<20), uint64(math.MaxUint64-1<<20), uint64(1<<20), uint64(1<<20))
	f.Fuzz(func(t *testing.T, freeStart, freeSize, start, size uint64) {
		if freeStart+freeSize < freeStart {
			t.Skip()
		}
		sm := &spaceManager{freeExts: []freeExtent{{physStart: freeStart, size: freeSize}}}
		sm.remove(start, size)
		var total uint64
		for _, fe := range sm.freeExts {
			total += fe.size
		}
		if total > freeSize {
			t.Fatalf("free space grew from %d to %d", freeSize, total)
		}
	})
}
