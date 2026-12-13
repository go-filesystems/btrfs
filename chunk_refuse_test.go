package filesystem_btrfs

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/go-volumes/safeio"
)

// chunkTreeImage returns an image whose chunk tree is one leaf holding the
// given CHUNK_ITEM payloads, keyed by the given logical starts.
func chunkTreeImage(t *testing.T, starts []uint64, items [][]byte) ([]byte, *superblock) {
	t.Helper()
	const rootPhys = 1 << 20
	img := make([]byte, 4<<20)
	sb := buildMinimalSB(testNodeSize, uint64(len(img)))
	sb.chunkLogAddr = rootPhys
	leaf := makeEmptyLeaf()
	binary.LittleEndian.PutUint64(leaf[0x30:], rootPhys)
	for i, d := range items {
		if err := leafInsertItem(leaf, key{256, 0xE4, starts[i]}, d); err != nil {
			t.Fatal(err)
		}
	}
	updateNodeCRC(leaf)
	copy(img[rootPhys:], leaf)
	return img, sb
}

func validChunk() []byte {
	d := make([]byte, chunkHeaderSize+chunkStripeSize)
	binary.LittleEndian.PutUint64(d[chunkSize:], 1<<20)
	binary.LittleEndian.PutUint16(d[chunkNumStripes:], 1)
	return d
}

// A chunk item shorter than one stripe is refused, not skipped.
func TestChunkItemShorterThanOneStripeRefused(t *testing.T) {
	// All zero, so num_stripes is 0: only the length check can refuse it (a
	// non-zero count is also caught later, by the stripes-fit check).
	short := make([]byte, chunkHeaderSize+chunkStripeSize-1)
	img, sb := chunkTreeImage(t, []uint64{1 << 40}, [][]byte{short})
	err := loadChunkTree(&rwaBuf{data: img}, 0, sb)
	if !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Fatalf("loadChunkTree = %v, want ErrOutOfBounds", err)
	}
}

// The same chunk key twice in the chunk tree is refused (a valid tree never
// repeats a key); the full-size item case is the control.
func TestChunkTreeRepeatedKeyRefused(t *testing.T) {
	img, sb := chunkTreeImage(t, []uint64{1 << 40}, [][]byte{validChunk()})
	if err := loadChunkTree(&rwaBuf{data: img}, 0, sb); err != nil {
		t.Fatalf("one chunk: %v", err)
	}
	img, sb = chunkTreeImage(t, []uint64{1 << 40, 1 << 40}, [][]byte{validChunk(), validChunk()})
	err := loadChunkTree(&rwaBuf{data: img}, 0, sb)
	if !errors.Is(err, safeio.ErrOutOfBounds) {
		t.Fatalf("loadChunkTree = %v, want ErrOutOfBounds", err)
	}
}
