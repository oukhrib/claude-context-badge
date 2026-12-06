package main

import (
	"encoding/hex"
	"testing"
)

// Hashes Chrome computed, read from a blockfile cache it wrote: keys (one per tail length) and the
// checksum of an entry's first 92 bytes.
func TestSuperFastHash(t *testing.T) {
	for _, c := range []struct {
		key  string
		hash uint32
	}{
		{"1/0/http://127.0.0.1:8765/favicon.ico", 0xb1481950},       // len%4 = 1
		{"1/0/http://127.0.0.1:8765/assets/extra4.js", 0xd7b41784},  // 2
		{"1/0/http://127.0.0.1:8765/assets/extra10.js", 0xd6902914}, // 3
	} {
		if h := superFastHash([]byte(c.key)); h != c.hash {
			t.Errorf("%s: %#x, want %#x", c.key, h, c.hash)
		}
	}
	entry, _ := hex.DecodeString("8417b4d7000000000a000090000000000000000000000000f5fd621356c02f002a0000000000000020010000400d000000000000000000003a0001a1080002b300000000000000000000000000000000000000000000000000000000")
	if h := superFastHash(entry); h != 0x65784f38 {
		t.Errorf("entry checksum %#x, want 0x65784f38", h)
	}
}

func TestBlockAllocation(t *testing.T) {
	bf := &bfFile{hdr: make([]byte, bfBlockHeader)}
	bf.set32(12, 256)
	bf.set32(20, 64) // 16 groups of 4 blocks
	bf.recount()
	empty := func() [4]int { return [4]int{bf.i32(24), bf.i32(28), bf.i32(32), bf.i32(36)} }
	if e := empty(); e != [4]int{0, 0, 0, 16} {
		t.Fatalf("empty %v", e)
	}
	// Each allocation takes the smallest free run that fits, from its first block, inside one group.
	for _, c := range []struct{ n, start int }{{1, 0}, {2, 1}, {3, 4}, {1, 3}, {4, 8}} {
		start, ok := bf.findFree(c.n)
		if !ok || start != c.start {
			t.Fatalf("%d blocks: got %d (%v), want %d", c.n, start, ok, c.start)
		}
		if err := bf.mark(start, c.n, true); err != nil {
			t.Fatal(err)
		}
	}
	// Groups 0 and 2 are full, group 1 has its last block free, 13 groups are empty.
	if e := empty(); e != [4]int{1, 0, 0, 13} || bf.i32(16) != 5 {
		t.Fatalf("empty %v, allocations %d", e, bf.i32(16))
	}
	if bf.mark(7, 1, false) == nil || bf.mark(0, 1, true) == nil {
		t.Fatal("marked blocks that were already in that state")
	}
	if err := bf.mark(4, 3, false); err != nil {
		t.Fatal(err)
	}
	if e := empty(); e != [4]int{0, 0, 0, 14} || bf.i32(16) != 4 {
		t.Fatalf("after free: empty %v, allocations %d", e, bf.i32(16))
	}
}

func TestBlockfileHelpers(t *testing.T) {
	for size, want := range map[int]int{1: 2, 1023: 2, 1024: 3, 4095: 3, 4096: 4, 16384: 4, 16385: 0} {
		if got := bfRequiredType(size); got != want {
			t.Errorf("type for %d bytes: %d, want %d", size, got, want)
		}
	}
	a := blockAddr(3, 4, 2, 8)
	if a != 0xb3020008 || !a.sane() || a.typ() != 3 || a.blocks() != 4 || a.file() != 2 || a.start() != 8 {
		t.Errorf("address %#x", uint32(a))
	}
	for key, want := range map[string]string{
		"1/0/https://x.test/a.js": "https://x.test/a.js",
		"1/0/_dk_https://claude.ai https://claude.ai https://x.test/a.js": "https://x.test/a.js",
		"0/12/https://x.test/a.js":                                    "https://x.test/a.js",
		"1/0/_dk_s_https://a.test https://a.test https://x.test/a.js": "https://x.test/a.js",
		"https://x.test/a.js":                                         "https://x.test/a.js",
	} {
		if got := keyURL(key); got != want {
			t.Errorf("keyURL(%q) = %q", key, got)
		}
	}
}
