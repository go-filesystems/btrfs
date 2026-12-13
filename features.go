package filesystem_btrfs

import (
	"errors"
	"fmt"
)

// ErrUnsupportedFeature is wrapped by the error every mutating operation
// returns on a filesystem whose superblock sets a feature flag this package
// does not maintain. Reading such a filesystem is unaffected: a write that
// ignored the flag could leave an image the kernel refuses to mount or
// silently corrupt a structure this package does not know about.
var ErrUnsupportedFeature = errors.New("btrfs: unsupported feature flag, filesystem is read-only")

// Incompat bits (fs/btrfs/fs.h, BTRFS_FEATURE_INCOMPAT_*) this package cannot
// keep consistent on a write: RAID5/6 parity, zoned allocation, the v2 extent
// tree, the RAID stripe tree and simple quotas.
const (
	incompatRAID56         uint64 = 1 << 7
	incompatZoned          uint64 = 1 << 12
	incompatExtentTreeV2   uint64 = 1 << 13
	incompatRAIDStripeTree uint64 = 1 << 14
	// include/uapi/linux/btrfs.h:338 (v6.12):
	//   #define BTRFS_FEATURE_INCOMPAT_SIMPLE_QUOTA	(1ULL << 16)
	// Bit 15 is unassigned.
	incompatSimpleQuota     uint64 = 1 << 16
	incompatKnownMask       uint64 = 1<<15 - 1 | 1<<16 // bits 0..14 and 16 are assigned by the kernel
	incompatWriteRefusedSet        = incompatRAID56 | incompatZoned | incompatExtentTreeV2 |
		incompatRAIDStripeTree | incompatSimpleQuota
)

// compat_ro bits (BTRFS_FEATURE_COMPAT_RO_*) this package cannot keep
// consistent: the block group tree. Bits 0..3 are the assigned ones
// (free space tree, its valid flag, verity, block group tree); everything
// above is unknown.
const (
	compatROFreeSpaceTree      uint64 = 1 << 0
	compatROFreeSpaceTreeValid uint64 = 1 << 1
	compatROBlockGroupTree     uint64 = 1 << 3
	compatROKnownMask          uint64 = 1<<4 - 1
)

// writeRefusal reports why writes must be refused, or nil. An unassigned bit
// is refused too: it was defined after this code and its meaning is unknown.
func (sb *superblock) writeRefusal() error {
	if sb.spaceErr != nil {
		return fmt.Errorf("btrfs: writes refused, the free-space map could not be built (reads still work): %w", sb.spaceErr)
	}
	if bad := sb.incompat & (incompatWriteRefusedSet | ^incompatKnownMask); bad != 0 {
		return fmt.Errorf("%w: incompat flags 0x%X", ErrUnsupportedFeature, bad)
	}
	if bad := sb.compatRO & (compatROBlockGroupTree | ^compatROKnownMask); bad != 0 {
		return fmt.Errorf("%w: compat_ro flags 0x%X", ErrUnsupportedFeature, bad)
	}
	return nil
}
