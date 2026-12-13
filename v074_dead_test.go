package filesystem_btrfs

import (
	"bytes"
	"encoding/binary"
	"errors"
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
