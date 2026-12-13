package filesystem_btrfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRootItemIsDead(t *testing.T) {
	mk := func(refs uint32, flags uint64) []byte {
		d := make([]byte, 439)
		binary.LittleEndian.PutUint32(d[0xD8:], refs)
		binary.LittleEndian.PutUint64(d[0xD0:], flags)
		return d
	}
	cases := []struct {
		name string
		d    []byte
		want bool
	}{
		{"live", mk(1, 0), false},
		{"refs zero", mk(0, 0), true},
		{"dead flag", mk(1, 1<<48), true},
		{"other flag", mk(1, 1<<0), false},
		{"short", make([]byte, 0xD8), false},
	}
	for _, c := range cases {
		if got := rootItemIsDead(c.d); got != c.want {
			t.Errorf("%s: rootItemIsDead = %v, want %v", c.name, got, c.want)
		}
	}
}

// #74 must not make Open fail on a deleted subvolume the kernel has not yet
// cleaned up: its tree blocks may be unreadable, a live tree's may not.
func TestBuildSpaceManager_DeadRootUnreadableIsTolerated(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 8<<20, FormatConfig{})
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
	sb := fs.sb
	data, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}

	// Pick a referenced tree that is none of the three walked first.
	var item []byte
	var victim uint64
	if err := walkLeaves(bytes.NewReader(data), 0, sb, sb.rootLogAddr, func(buf []byte, items []leafItem) error {
		for _, it := range items {
			if it.k.typ != typeRootItem || item != nil {
				continue
			}
			d := it.data(buf)
			if len(d) < 0xDC {
				continue
			}
			b := binary.LittleEndian.Uint64(d[rootItemOffBytenr:])
			if b != 0 && b != sb.chunkLogAddr && b != fs.fsTreeRoot {
				item = append([]byte(nil), d...)
				victim = b
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if item == nil {
		t.Fatal("no referenced tree in the fixture; the test would be vacuous")
	}
	phys, err := sb.logToPhys(victim)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("block discarded")
	run := func(refs uint32) error {
		patched := append([]byte(nil), data...)
		dead := append([]byte(nil), item...)
		binary.LittleEndian.PutUint32(dead[0xD8:], refs)
		at := bytes.Index(patched, item)
		if at < 0 {
			t.Fatal("root item bytes not found in the image")
		}
		copy(patched[at:], dead)
		// re-seal the leaf holding the item (tree blocks are node-aligned here)
		ls := at - at%int(sb.nodeSize)
		updateNodeCRC(patched[ls : ls+int(sb.nodeSize)])
		r := rangeFailReader{r: bytes.NewReader(patched), lo: phys, hi: phys + int64(sb.nodeSize), err: sentinel}
		_, err := buildSpaceManager(r, 0, sb, fs.fsTreeRoot)
		return err
	}
	if err := run(1); !errors.Is(err, sentinel) {
		t.Errorf("live tree unreadable: err = %v, want sentinel", err)
	}
	if err := run(0); err != nil {
		t.Errorf("deleted tree unreadable: err = %v, want nil", err)
	}
}

// A file's data extent must be absent from the free list the space manager
// builds: the allocator must never hand out a live data block.
func TestBuildSpaceManager_DataExtentIsNotFree(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 8<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f0.WriteFile("/big.bin", bytes.Repeat([]byte{7}, 64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	raw, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	sm, err := buildSpaceManager(raw, 0, fs.sb, fs.fsTreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	if err := walkLeaves(raw, 0, fs.sb, fs.fsTreeRoot, func(buf []byte, items []leafItem) error {
		for _, it := range items {
			d := it.data(buf)
			if it.k.typ != typeExtentData || len(d) < extDataRegularSize || d[extDataOffType] != extentDataRegular {
				continue
			}
			bytenr := binary.LittleEndian.Uint64(d[extDataOffDiskBytenr:])
			n := binary.LittleEndian.Uint64(d[extDataOffDiskNumBytes:])
			if bytenr == 0 {
				continue
			}
			phys, _, err := fs.sb.physRange(bytenr, n)
			if err != nil {
				return err
			}
			seen++
			for _, fe := range sm.freeExts {
				if uint64(phys) < fe.physStart+fe.size && fe.physStart < uint64(phys)+n {
					t.Errorf("data extent [0x%X,+0x%X) overlaps free extent [0x%X,+0x%X)", phys, n, fe.physStart, fe.size)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("no regular data extent in the fixture; the test would be vacuous")
	}
}

// A tree being dropped may have lost some nodes; the nodes still allocated
// beside the lost one must stay reserved (the kernel's cleaner resumes there).
func TestWalkNodeAddrsLenient_KeepsSiblings(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 32<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		if err := f0.WriteFile(fmt.Sprintf("/file-with-a-long-name-%04d.txt", i), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	raw, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	sb := fs.sb

	root, err := readNode(raw, 0, sb, fs.fsTreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	hdr := parseNodeHeader(root)
	if hdr.level == 0 || hdr.nItems < 2 {
		t.Fatalf("fs tree root level %d with %d items: fixture too small to have siblings", hdr.level, hdr.nItems)
	}
	first := binary.LittleEndian.Uint64(root[nodeHdrSize+17:])
	phys, err := sb.logToPhys(first)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("block gone")
	r := rangeFailReader{r: raw, lo: phys, hi: phys + int64(sb.nodeSize), err: sentinel}

	count := func(walk func(io.ReaderAt, int64, *superblock, uint64, func(uint64) error) error) (int, error) {
		n := 0
		err := walk(r, 0, sb, fs.fsTreeRoot, func(uint64) error { n++; return nil })
		return n, err
	}
	if _, err := count(walkNodeAddrs); !errors.Is(err, sentinel) {
		t.Errorf("strict walk: err = %v, want sentinel", err)
	}
	n, err := count(walkNodeAddrsLenient)
	if err != nil {
		t.Fatalf("lenient walk: %v", err)
	}
	if want := 1 + int(hdr.nItems); n < want {
		t.Errorf("lenient walk visited %d nodes, want at least %d (root + every child, including siblings of the lost one)", n, want)
	}
}

// A child pointer the chunk map cannot place ends only its own subtree in a
// lenient walk; the strict walk refuses.
func TestWalkNodeAddrsLenient_UnmappedChild(t *testing.T) {
	img := filepath.Join(t.TempDir(), "f.img")
	f0, err := Format(img, 32<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		if err := f0.WriteFile(fmt.Sprintf("/file-with-a-long-name-%04d.txt", i), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	defer fs.Close()
	sb := fs.sb
	data, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	rootPhys, err := sb.logToPhys(fs.fsTreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	node := data[rootPhys : rootPhys+int64(sb.nodeSize)]
	hdr := parseNodeHeader(node)
	if hdr.level == 0 || hdr.nItems < 2 {
		t.Fatal("fixture too small to have siblings")
	}
	binary.LittleEndian.PutUint64(node[nodeHdrSize+17:], 0x7FFF00000000) // unmapped
	updateNodeCRC(node)
	r := bytes.NewReader(data)

	sm := &spaceManager{}
	fn := sm.reserveNode(sb)
	if err := walkNodeAddrs(r, 0, sb, fs.fsTreeRoot, fn); err == nil {
		t.Error("strict walk: nil error for an unmapped child")
	}
	n := 0
	if err := walkNodeAddrsLenient(r, 0, sb, fs.fsTreeRoot, func(a uint64) error { n++; return fn(a) }); err != nil {
		t.Fatalf("lenient walk: %v", err)
	}
	if want := int(hdr.nItems); n < want {
		t.Errorf("lenient walk visited %d nodes, want at least %d", n, want)
	}
}

// An unreadable node of a live tree must not make Open fail (reads need no
// free-space map, and the kernel's own mount may well succeed); it must make
// every write refuse, with the cause.
func TestOpen_UnreadableLiveTreeRefusesWritesNotReads(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "f.img")
	f0, err := Format(img, 8<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f0.WriteFile("/a.txt", []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	f0.Close()
	fsys, err := Open(img, 0)
	if err != nil {
		t.Fatal(err)
	}
	fs := fsys.(*btrfsFS)
	sb := fs.sb
	data, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	var victim uint64
	if err := walkLeaves(bytes.NewReader(data), 0, sb, sb.rootLogAddr, func(buf []byte, items []leafItem) error {
		for _, it := range items {
			d := it.data(buf)
			if it.k.typ != typeRootItem || len(d) < 0xDC || victim != 0 {
				continue
			}
			b := binary.LittleEndian.Uint64(d[rootItemOffBytenr:])
			if b != 0 && b != sb.chunkLogAddr && b != fs.fsTreeRoot && binary.LittleEndian.Uint32(d[0xD8:]) != 0 {
				victim = b
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fs.Close()
	if victim == 0 {
		t.Fatal("no live referenced tree in the fixture; the test would be vacuous")
	}
	// Point the victim's ROOT_ITEM at an unmapped address and re-seal the
	// root leaf: the tree is unreadable, but not by a checksum failure (which
	// keeps failing Open).
	rp, err := sb.logToPhys(sb.rootLogAddr)
	if err != nil {
		t.Fatal(err)
	}
	rootLeaf := data[rp : rp+int64(sb.nodeSize)]
	patched := false
	for _, it := range parseLeafItems(rootLeaf, parseNodeHeader(rootLeaf).nItems) {
		d := it.data(rootLeaf)
		if it.k.typ == typeRootItem && len(d) >= 0xDC && binary.LittleEndian.Uint64(d[rootItemOffBytenr:]) == victim {
			binary.LittleEndian.PutUint64(d[rootItemOffBytenr:], 0x999000)
			patched = true
			break
		}
	}
	if !patched {
		t.Fatal("victim root item not found in the root leaf")
	}
	updateNodeCRC(rootLeaf)
	if err := os.WriteFile(img, data, 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := Open(img, 0)
	if err != nil {
		t.Fatalf("Open must succeed: %v", err)
	}
	defer g.Close()
	if got, err := g.ReadFile("/a.txt"); err != nil || string(got) != "hello" {
		t.Errorf("ReadFile = %q, %v", got, err)
	}
	if err := g.WriteFile("/b.txt", []byte("x"), 0o644); err == nil {
		t.Error("WriteFile succeeded on an incomplete free-space map")
	}
	if err := g.MkDir("/d", 0o755); err == nil {
		t.Error("MkDir succeeded on an incomplete free-space map")
	}
}

func TestWriteRefusal_SpaceErr(t *testing.T) {
	sentinel := errors.New("cause")
	if err := (&superblock{spaceErr: sentinel}).writeRefusal(); !errors.Is(err, sentinel) {
		t.Errorf("writeRefusal = %v, want wrapped cause", err)
	}
	if err := (&superblock{}).writeRefusal(); err != nil {
		t.Errorf("writeRefusal on a plain superblock = %v, want nil", err)
	}
}
