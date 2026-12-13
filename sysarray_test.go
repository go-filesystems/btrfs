package filesystem_btrfs

import (
	"encoding/binary"
	"strings"
	"testing"
)

// TestParseSysChunkArray_StripesBeyondArrayRefused: a chunk item that claims
// more stripes than the array holds is refused, not parsed with fewer.
func TestParseSysChunkArray_StripesBeyondArrayRefused(t *testing.T) {
	le := binary.LittleEndian
	data := make([]byte, keySize+chunkHeaderSize+chunkStripeSize)
	data[8] = 0xE4
	chunk := data[keySize:]
	le.PutUint64(chunk[chunkSize:], 1<<20)
	le.PutUint16(chunk[chunkNumStripes:], 2) // one stripe present, two claimed
	_, err := parseSysChunkArray(le, data, 1)
	if err == nil || !strings.Contains(err.Error(), "do not fit") {
		t.Fatalf("err = %v, want a 'do not fit' refusal", err)
	}

	// One stripe claimed and present: accepted.
	le.PutUint16(chunk[chunkNumStripes:], 1)
	if _, err := parseSysChunkArray(le, data, 1); err != nil {
		t.Fatalf("exact fit refused: %v", err)
	}
}
