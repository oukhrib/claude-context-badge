package main

// Chromium's "blockfile" disk cache: the format of Claude's web cache on Windows (macOS and Linux use the
// "simple" cache, one file per entry). Entries live inside a few shared files:
//
//	index      header + hash table: bucket = hash(key) & (table_len-1), chained through each entry's next
//	data_0     36-byte rankings nodes (the LRU lists)
//	data_1     256-byte blocks: entries (EntryStore) and small streams
//	data_2/3   1 KB / 4 KB blocks; data_4 and up extend any of them (chained through next_file)
//	f_XXXXXX   a stream over 16 KB, one file each
//
// A block file is an 8 KB header with an allocation bitmap, then fixed-size blocks. A stream takes 1-4
// contiguous blocks of the smallest size that fits. An HTTP entry's stream 0 is the response info
// (headers) and stream 1 the body.
//
// Chromium keeps the index mapped and the counters in memory while it runs, so we change these files only
// while no Claude has them open (on Windows, an exclusive open of index proves it). A change writes the new
// streams to free blocks, marks them used, points the entry at them, and only then frees the old blocks:
// the entry never points at a free block, so an interruption can at worst leak a few blocks.
// Layouts: net/disk_cache/blockfile/disk_format.h and disk_format_base.h (Chromium 156).

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	bfIndexMagic   = 0xC103CAC3
	bfIndexVersion = 0x30000 // 3.0; other versions are only read
	bfBlockMagic   = 0xC104CAC3
	bfBlockVersion = 0x20000
	bfIndexHeader  = 368  // IndexHeader; the hash table follows
	bfBlockHeader  = 8192 // BlockFileHeader; the blocks follow
	bfMaxBlocks    = (bfBlockHeader - 80) * 8
	bfGrowBy       = 1024     // blocks Chromium adds to a full block file
	bfMaxBlockData = 4 * 4096 // a larger stream gets its own f_ file
	bfMaxChain     = 10_000   // entries per bucket; more means a loop
	bfExternal     = 0        // address types (bits 28-30)
	bfBlock256     = 2
	bfBlock4K      = 4
)

var (
	bfBlockSize = [...]int{1: 36, 2: 256, 3: 1024, 4: 4096} // by address type
	// bfRunFree is the number of free blocks at the top of a 4-block group, by its 4 bitmap bits.
	bfRunFree = [16]int{4, 3, 2, 2, 1, 1, 1, 1}

	errCacheInUse = errors.New("Claude has its cache open")
)

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// isBlockfile: a cache folder in the blockfile format (the simple cache has an index file too, but no data_1).
func isBlockfile(cacheDir string) bool {
	return fileExists(filepath.Join(cacheDir, "data_1")) && fileExists(filepath.Join(cacheDir, "index"))
}

// superFastHash is Chromium's base::PersistentHash (Paul Hsieh's SuperFastHash), used for keys and checksums.
func superFastHash(data []byte) uint32 {
	if len(data) == 0 {
		return 0
	}
	hash := uint32(len(data))
	get16 := func(b []byte) uint32 { return uint32(b[0]) | uint32(b[1])<<8 }
	rem := len(data) & 3
	for ; len(data) >= 4; data = data[4:] {
		hash += get16(data)
		tmp := get16(data[2:])<<11 ^ hash
		hash = hash<<16 ^ tmp
		hash += hash >> 11
	}
	switch rem { // the tail bytes are signed chars in Chromium's copy
	case 3:
		hash += get16(data)
		hash ^= hash << 16
		hash ^= uint32(int32(int8(data[2])) << 18)
		hash += hash >> 11
	case 2:
		hash += get16(data)
		hash ^= hash << 11
		hash += hash >> 17
	case 1:
		hash += uint32(int32(int8(data[0])))
		hash ^= hash << 10
		hash += hash >> 1
	}
	hash ^= hash << 3
	hash += hash >> 5
	hash ^= hash << 4
	hash += hash >> 17
	hash ^= hash << 25
	hash += hash >> 6
	return hash
}

// bfAddr is a CacheAddr. Bit 31: in use. Bits 28-30: type (0 = an f_ file numbered by bits 0-27; 1-4 = a
// block file with 36 / 256 / 1K / 4K blocks). Block files: bits 24-25 = blocks - 1, 16-23 = data_N, 0-15 = first block.
type bfAddr uint32

func (a bfAddr) set() bool      { return a&0x80000000 != 0 }
func (a bfAddr) typ() int       { return int(a>>28) & 7 }
func (a bfAddr) external() bool { return a.typ() == bfExternal }
func (a bfAddr) fileNum() int   { return int(a & 0x0fffffff) }
func (a bfAddr) blocks() int    { return int(a>>24)&3 + 1 }
func (a bfAddr) file() int      { return int(a>>16) & 0xff }
func (a bfAddr) start() int     { return int(a & 0xffff) }

// sane is Chromium's Addr::SanityCheck.
func (a bfAddr) sane() bool {
	if !a.set() {
		return a == 0
	}
	return a.typ() <= bfBlock4K && (a.external() || a&0x0c000000 == 0)
}

func blockAddr(typ, n, file, start int) bfAddr {
	return bfAddr(0x80000000 | uint32(typ)<<28 | uint32(n-1)<<24 | uint32(file)<<16 | uint32(start))
}

// bfRequiredType is Chromium's Addr::RequiredFileType.
func bfRequiredType(size int) int {
	switch {
	case size < 1024:
		return bfBlock256
	case size < 4096:
		return 3
	case size <= bfMaxBlockData:
		return bfBlock4K
	}
	return bfExternal
}

// ── Reading ─────────────────────────────────────────────────────────────────────────────────────────────

type bfCache struct {
	dir      string
	index    *os.File
	hdr      []byte // IndexHeader: magic@0 version@4 last_file@16 table_len@28 num_bytes@48 (int64)
	tableLen int
	files    map[int]*bfFile // data_N, opened when needed
	write    bool
	created  []string // f_ files made by an unfinished change
	broken   error    // set when a change failed midway: no more changes
}

type bfFile struct {
	num     int
	f       *os.File
	hdr     []byte // BlockFileHeader, see below
	size    int64  // file length when opened
	changed bool
}

// openBlockfile opens a cache to read, or (write) to change; that fails with errCacheInUse while a
// Claude uses it (Windows; elsewhere the caller checks that Claude isn't running).
func openBlockfile(dir string, write bool) (*bfCache, error) {
	path := filepath.Join(dir, "index")
	var f *os.File
	var err error
	if write {
		f, err = openExclusive(path)
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil, err
	}
	c := &bfCache{dir: dir, index: f, hdr: make([]byte, bfIndexHeader), files: map[int]*bfFile{}, write: write}
	if err := c.load(); err != nil {
		f.Close()
		return nil, err
	}
	return c, nil
}

func (c *bfCache) load() error {
	if _, err := c.index.ReadAt(c.hdr, 0); err != nil {
		return fmt.Errorf("index: %w", err)
	}
	if le32(c.hdr) != bfIndexMagic {
		return errors.New("index: not a blockfile cache")
	}
	if v := le32(c.hdr[4:]); v != bfIndexVersion && (c.write || v>>16 != 2) {
		return fmt.Errorf("index: unsupported version %#x", v)
	}
	n := int(le32(c.hdr[28:]))
	if n == 0 {
		n = 0x10000
	}
	st, err := c.index.Stat()
	if err != nil {
		return err
	}
	if n&0xffff != 0 || n > 1<<24 || st.Size() < int64(bfIndexHeader+4*n) {
		return errors.New("index: bad hash table")
	}
	c.tableLen = n
	return nil
}

func (c *bfCache) close() {
	for _, bf := range c.files {
		bf.f.Close()
	}
	c.index.Close()
}

// BlockFileHeader: magic@0 version@4 this_file@8 next_file@10 (int16) entry_size@12 num_entries@16 (allocations)
// max_entries@20 (blocks) empty[4]@24 hints[4]@40 updating@56 user[5]@60 allocation_map[2028]@80.
func (bf *bfFile) i32(off int) int         { return int(int32(le32(bf.hdr[off:]))) }
func (bf *bfFile) set32(off, v int)        { binary.LittleEndian.PutUint32(bf.hdr[off:], uint32(int32(v))) }
func (bf *bfFile) nextFile() int           { return int(int16(binary.LittleEndian.Uint16(bf.hdr[10:]))) }
func (bf *bfFile) blockSize() int          { return bf.i32(12) }
func (bf *bfFile) maxBlocks() int          { return bf.i32(20) }
func (bf *bfFile) word(i int) uint32       { return le32(bf.hdr[80+4*i:]) }
func (bf *bfFile) setWord(i int, v uint32) { binary.LittleEndian.PutUint32(bf.hdr[80+4*i:], v) }

func (c *bfCache) file(n int) (*bfFile, error) {
	if bf := c.files[n]; bf != nil {
		return bf, nil
	}
	if n < 0 || n > 255 {
		return nil, fmt.Errorf("bad block file %d", n)
	}
	flag := os.O_RDONLY
	if c.write {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(filepath.Join(c.dir, fmt.Sprintf("data_%d", n)), flag, 0)
	if err != nil {
		return nil, err
	}
	bf := &bfFile{num: n, f: f, hdr: make([]byte, bfBlockHeader)}
	err = bf.check()
	if err == nil && c.write {
		err = bf.clean()
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("data_%d: %w", n, err)
	}
	c.files[n] = bf
	return bf, nil
}

func (bf *bfFile) check() error {
	if _, err := bf.f.ReadAt(bf.hdr, 0); err != nil {
		return err
	}
	st, err := bf.f.Stat()
	if err != nil {
		return err
	}
	bf.size = st.Size()
	bs, max := bf.blockSize(), bf.maxBlocks()
	if le32(bf.hdr) != bfBlockMagic || le32(bf.hdr[4:]) != bfBlockVersion || bf.i32(8)&0xffff != bf.num ||
		(bs != 36 && bs != 256 && bs != 1024 && bs != 4096) || max < 0 || max > bfMaxBlocks || max%32 != 0 {
		return errors.New("not a block file")
	}
	if bf.size < int64(bfBlockHeader+max*bs) {
		return errors.New("shorter than its header says")
	}
	return nil
}

// clean: Chromium closed this file normally (not mid-update, sized as its header says), so we may change it.
func (bf *bfFile) clean() error {
	if bf.i32(56) != 0 {
		return errors.New("left mid-update; Claude repairs it when it next starts")
	}
	if bf.size != int64(bfBlockHeader+bf.maxBlocks()*bf.blockSize()) {
		return errors.New("unexpected size")
	}
	return nil
}

// locate checks that size bytes fit in a's blocks and returns their file and offset.
func (c *bfCache) locate(a bfAddr, size int) (*bfFile, int64, error) {
	if !a.set() || !a.sane() || a.external() {
		return nil, 0, fmt.Errorf("bad block address %#x", uint32(a))
	}
	bs := bfBlockSize[a.typ()]
	if size > a.blocks()*bs || a.start()/4 != (a.start()+a.blocks()-1)/4 {
		return nil, 0, fmt.Errorf("bad block address %#x", uint32(a))
	}
	bf, err := c.file(a.file())
	if err != nil {
		return nil, 0, err
	}
	if bf.blockSize() != bs || a.start()+a.blocks() > bf.maxBlocks() {
		return nil, 0, fmt.Errorf("address %#x is outside data_%d", uint32(a), a.file())
	}
	return bf, int64(bfBlockHeader + a.start()*bs), nil
}

func (c *bfCache) extPath(a bfAddr) string {
	return filepath.Join(c.dir, fmt.Sprintf("f_%06x", a.fileNum()))
}

// readStream reads size bytes stored at a.
func (c *bfCache) readStream(a bfAddr, size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	if size < 0 || !a.set() || !a.sane() {
		return nil, fmt.Errorf("bad stream address %#x", uint32(a))
	}
	buf := make([]byte, size)
	if a.external() {
		f, err := os.Open(c.extPath(a))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		_, err = io.ReadFull(f, buf)
		return buf, err
	}
	bf, off, err := c.locate(a, size)
	if err != nil {
		return nil, err
	}
	_, err = bf.f.ReadAt(buf, off)
	return buf, err
}

// bfEntry is an EntryStore: hash@0 next@4 rankings_node@8 reuse_count@12 refetch_count@16 state@20
// creation_time@24 key_len@32 long_key@36 data_size[4]@40 data_addr[4]@56 flags@72 self_hash@92
// (SuperFastHash of the first 92 bytes; 0 = none) key@96 (it may run on into the entry's next blocks).
type bfEntry struct {
	addr bfAddr
	raw  []byte
	key  string
}

func (e *bfEntry) u32(off int) uint32 { return le32(e.raw[off:]) }
func (e *bfEntry) next() bfAddr       { return bfAddr(e.u32(4)) }
func (e *bfEntry) normal() bool       { return e.u32(20) == 0 } // not evicted or doomed
func (e *bfEntry) created() uint64    { return binary.LittleEndian.Uint64(e.raw[24:]) }
func (e *bfEntry) size(i int) int     { return int(int32(e.u32(40 + 4*i))) }
func (e *bfEntry) data(i int) bfAddr  { return bfAddr(e.u32(56 + 4*i)) }

func (c *bfCache) entryAt(a bfAddr) (*bfEntry, error) {
	if !a.set() || !a.sane() || a.typ() != bfBlock256 {
		return nil, fmt.Errorf("bad entry address %#x", uint32(a))
	}
	raw, err := c.readStream(a, a.blocks()*256)
	if err != nil {
		return nil, err
	}
	e := &bfEntry{addr: a, raw: raw}
	if h := e.u32(92); h != 0 && h != superFastHash(raw[:92]) {
		return nil, fmt.Errorf("entry %#x: bad checksum", uint32(a))
	}
	n := int(int32(e.u32(32)))
	if long := bfAddr(e.u32(36)); long != 0 {
		if n <= 0 || n > 1<<16 {
			return nil, fmt.Errorf("entry %#x: bad key", uint32(a))
		}
		k, err := c.readStream(long, n)
		if err != nil {
			return nil, err
		}
		e.key = string(k)
	} else {
		if n <= 0 || 96+n >= len(raw) {
			return nil, fmt.Errorf("entry %#x: bad key", uint32(a))
		}
		e.key = string(raw[96 : 96+n])
	}
	return e, nil
}

// find returns the entry stored under key (os.ErrNotExist if there is none).
func (c *bfCache) find(key string) (*bfEntry, error) {
	h := superFastHash([]byte(key))
	var b [4]byte
	if _, err := c.index.ReadAt(b[:], int64(bfIndexHeader+4*int(h&uint32(c.tableLen-1)))); err != nil {
		return nil, err
	}
	a := bfAddr(le32(b[:]))
	for i := 0; a != 0 && i < bfMaxChain; i++ {
		e, err := c.entryAt(a)
		if err != nil {
			return nil, err
		}
		if e.u32(0) == h && e.key == key && e.normal() {
			return e, nil
		}
		a = e.next()
	}
	return nil, os.ErrNotExist
}

// each calls fn for every entry (slow: reads all of them).
func (c *bfCache) each(fn func(*bfEntry)) error {
	table := make([]byte, 4*c.tableLen)
	if _, err := c.index.ReadAt(table, bfIndexHeader); err != nil {
		return err
	}
	for i := 0; i < c.tableLen; i++ {
		a := bfAddr(le32(table[4*i:]))
		for n := 0; a != 0 && n < bfMaxChain; n++ {
			e, err := c.entryAt(a)
			if err != nil {
				break
			}
			if e.normal() {
				fn(e)
			}
			a = e.next()
		}
	}
	return nil
}

// streams returns an HTTP entry's response info (stream 0) and body (stream 1).
func (c *bfCache) streams(e *bfEntry) (info, body []byte, err error) {
	if info, err = c.readStream(e.data(0), e.size(0)); err == nil {
		body, err = c.readStream(e.data(1), e.size(1))
	}
	return
}

// ── Changing ────────────────────────────────────────────────────────────────────────────────────────────

// findFree finds n free blocks inside one aligned group of 4 (a stream never crosses one), preferring the
// smallest free run that fits, as Chromium does, and returns the first block.
func (bf *bfFile) findFree(n int) (int, bool) {
	best, bestRun := 0, 5
	for w := 0; w < bf.maxBlocks()/32; w++ {
		m := bf.word(w)
		for j := 0; j < 8; j++ {
			if run := bfRunFree[m>>(4*j)&0xf]; run >= n && run < bestRun {
				best, bestRun = w*32+j*4+4-run, run
				if run == n {
					return best, true
				}
			}
		}
	}
	return best, bestRun <= 4
}

// mark sets n blocks from start as used (or free) and redoes the counters. It refuses blocks that aren't
// in the state it expects.
func (bf *bfFile) mark(start, n int, used bool) error {
	for b := start; b < start+n; b++ {
		if inUse := bf.word(b/32)&(1<<(b%32)) != 0; inUse == used {
			return fmt.Errorf("data_%d block %d: unexpected state", bf.num, b)
		}
	}
	for b := start; b < start+n; b++ {
		bf.setWord(b/32, bf.word(b/32)^1<<(b%32))
	}
	if used {
		bf.set32(16, bf.i32(16)+1) // num_entries counts allocations
	} else if bf.i32(16) > 0 {
		bf.set32(16, bf.i32(16)-1)
	}
	bf.recount()
	bf.changed = true
	return nil
}

// recount sets empty[i] (groups whose top run of free blocks is i+1 long) from the bitmap and clears the
// search hints, like Chromium's FixAllocationCounters.
func (bf *bfFile) recount() {
	var empty [4]int
	for w := 0; w < bf.maxBlocks()/32; w++ {
		m := bf.word(w)
		for j := 0; j < 8; j++ {
			if run := bfRunFree[m>>(4*j)&0xf]; run > 0 {
				empty[run-1]++
			}
		}
	}
	for i, v := range empty {
		bf.set32(24+4*i, v)
		bf.set32(40+4*i, 0)
	}
}

// grow adds 1024 free blocks to a block file, as Chromium does when one is full.
func (bf *bfFile) grow() error {
	max := bf.maxBlocks() + bfGrowBy
	if max > bfMaxBlocks {
		return errors.New("the cache's block files are full")
	}
	for w := bf.maxBlocks() / 32; w < max/32; w++ {
		if bf.word(w) != 0 {
			return fmt.Errorf("data_%d: stray bits in its block map", bf.num)
		}
	}
	if err := bf.f.Truncate(int64(bfBlockHeader + max*bf.blockSize())); err != nil {
		return err
	}
	bf.set32(20, max)
	bf.recount()
	bf.changed = true
	return nil
}

// alloc reserves room for size bytes the way Chromium does: 1-4 contiguous blocks of the smallest block
// size that fits, in data_1/2/3 or the files chained after them, or a new f_ file over 16 KB.
func (c *bfCache) alloc(size int) (bfAddr, error) {
	typ := bfRequiredType(size)
	if typ == bfExternal {
		return c.newExternal()
	}
	bs := bfBlockSize[typ]
	n := (size + bs - 1) / bs
	var last *bfFile
	for num, hops := typ-1, 0; hops < 64; hops++ {
		bf, err := c.file(num)
		if err != nil {
			return 0, err
		}
		if bf.blockSize() != bs {
			return 0, fmt.Errorf("data_%d has %d-byte blocks, not %d", num, bf.blockSize(), bs)
		}
		if start, ok := bf.findFree(n); ok {
			return blockAddr(typ, n, num, start), bf.mark(start, n, true)
		}
		last = bf
		if num = bf.nextFile(); num == 0 {
			break
		}
	}
	if last == nil {
		return 0, errors.New("no block file")
	}
	if err := last.grow(); err != nil {
		return 0, err
	}
	start, ok := last.findFree(n)
	if !ok {
		return 0, errors.New("no free blocks after growing")
	}
	return blockAddr(typ, n, last.num, start), last.mark(start, n, true)
}

// newExternal creates the next unused f_ file (Chromium's CreateExternalFile).
func (c *bfCache) newExternal() (bfAddr, error) {
	num := int(le32(c.hdr[16:])) + 1 // last_file + 1
	for i := 0; i < 1000; i, num = i+1, num+1 {
		if num <= 0 || num > 0x0fffffff {
			num = 1
		}
		a := bfAddr(0x80000000 | uint32(num))
		f, err := os.OpenFile(c.extPath(a), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			f.Close()
			c.created = append(c.created, c.extPath(a))
			binary.LittleEndian.PutUint32(c.hdr[16:], uint32(num))
			return a, nil
		}
		if !os.IsExist(err) {
			return 0, err
		}
	}
	return 0, errors.New("no free f_ file name")
}

func (c *bfCache) writeStream(a bfAddr, data []byte) error {
	if a.external() {
		return os.WriteFile(c.extPath(a), data, 0o600)
	}
	bf, off, err := c.locate(a, len(data))
	if err != nil {
		return err
	}
	_, err = bf.f.WriteAt(data, off)
	return err
}

// flush writes the block file headers that changed.
func (c *bfCache) flush() error {
	for _, bf := range c.files {
		if bf.changed {
			if _, err := bf.f.WriteAt(bf.hdr, 0); err != nil {
				return err
			}
			bf.changed = false
		}
	}
	return nil
}

// abandon drops a change that failed before anything was marked used: it re-reads the headers, shrinks
// grown files back and deletes new f_ files. On disk, at most some free blocks were written.
func (c *bfCache) abandon() {
	for _, bf := range c.files {
		if bf.changed {
			bf.f.ReadAt(bf.hdr, 0)
			bf.f.Truncate(bf.size) // clean() checked it matched the header
			bf.changed = false
		}
	}
	c.index.ReadAt(c.hdr, 0)
	for _, p := range c.created {
		os.Remove(p)
	}
	c.created = nil
}

// replace stores new response info and body for e, keeping the cache valid at every step.
func (c *bfCache) replace(e *bfEntry, info, body []byte) (err error) {
	if !c.write {
		return errors.New("cache opened read-only")
	}
	if c.broken != nil {
		return c.broken
	}
	defer func() {
		if err != nil {
			c.broken = fmt.Errorf("an earlier change failed: %w", err) // the headers in memory may be off now
		}
	}()
	var addrs [2]bfAddr
	for i, d := range [][]byte{info, body} {
		a, err := c.alloc(len(d))
		if err == nil {
			err = c.writeStream(a, d)
		}
		if err != nil {
			c.abandon()
			return err
		}
		addrs[i] = a
	}
	// 1. The new blocks are marked used before anything points at them.
	if err := c.flush(); err != nil {
		return err
	}
	// 2. The entry (its first block holds everything that changes) points at them.
	rec := append([]byte(nil), e.raw[:256]...)
	binary.LittleEndian.PutUint32(rec[40:], uint32(len(info)))
	binary.LittleEndian.PutUint32(rec[44:], uint32(len(body)))
	binary.LittleEndian.PutUint32(rec[56:], uint32(addrs[0]))
	binary.LittleEndian.PutUint32(rec[60:], uint32(addrs[1]))
	binary.LittleEndian.PutUint32(rec[92:], superFastHash(rec[:92]))
	bf, off, err := c.locate(e.addr, 256)
	if err != nil {
		return err
	}
	if _, err := bf.f.WriteAt(rec, off); err != nil {
		return err
	}
	c.created = nil
	old, oldBytes := [2]bfAddr{e.data(0), e.data(1)}, e.size(0)+e.size(1)
	copy(e.raw, rec)
	// 3. The old blocks are freed.
	var gone []string
	for _, a := range old {
		switch {
		case !a.set():
		case a.external():
			gone = append(gone, c.extPath(a))
		default:
			if bf, _, err := c.locate(a, 0); err == nil {
				bf.mark(a.start(), a.blocks(), false)
			}
		}
	}
	if err := c.flush(); err != nil {
		return err
	}
	for _, p := range gone {
		os.Remove(p)
	}
	// 4. The total the cache keeps for eviction, and last_file if an f_ file was made.
	nb := int64(binary.LittleEndian.Uint64(c.hdr[48:])) + int64(len(info)+len(body)-oldBytes)
	binary.LittleEndian.PutUint64(c.hdr[48:], uint64(max(nb, 0)))
	_, err = c.index.WriteAt(c.hdr, 0)
	return err
}

// ── The badge in a blockfile cache ──────────────────────────────────────────────────────────────────────

// bfBackup is Claude's original entry, saved before the first patch.
type bfBackup struct {
	Key  string `json:"key"`
	Info []byte `json:"info"` // response info (headers)
	Body []byte `json:"body"`
}

func bfBackupPath(backupDir, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(backupDir, "blockfile-"+hex.EncodeToString(sum[:8])+".json")
}

func bfBackups(backupDir string) []string {
	m, _ := filepath.Glob(filepath.Join(backupDir, "blockfile-*.json"))
	return m
}

// patch appends the badge to the script stored under key. Returns true if it changed the entry.
func (c *bfCache) patch(key string, badge []byte, backupDir string) (bool, error) {
	e, err := c.find(key)
	if err != nil {
		return false, err
	}
	info, body, err := c.streams(e)
	if err != nil {
		return false, err
	}
	enc := encodingOf(info)
	js, err := decode(body, enc)
	if err != nil {
		return false, err
	}
	out, changed, fresh := withBadge(js, badge)
	if !changed {
		return false, nil
	}
	if fresh {
		b, _ := json.Marshal(bfBackup{key, info, body})
		if err := writeAtomic(bfBackupPath(backupDir, key), b, 0o600); err != nil {
			return false, fmt.Errorf("backup: %w", err)
		}
	}
	newBody := encode(out, enc)
	newInfo, err := fixHeaders(info, len(newBody))
	if err != nil {
		return false, err
	}
	return true, c.replace(e, newInfo, newBody)
}

// unpatch puts back the original of a patched entry: the backup, or else the script minus the badge.
// Returns false if the entry is gone or has no badge.
func (c *bfCache) unpatch(key string, b *bfBackup) (bool, error) {
	e, err := c.find(key)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	info, body, err := c.streams(e)
	if err != nil {
		return false, err
	}
	enc := encodingOf(info)
	js, err := decode(body, enc)
	if err != nil {
		return false, err
	}
	orig, had := withoutBadge(js)
	if !had {
		return false, nil
	}
	if b != nil {
		return true, c.replace(e, b.Info, b.Body)
	}
	newBody := encode(orig, enc)
	newInfo, err := fixHeaders(info, len(newBody))
	if err != nil {
		return false, err
	}
	return true, c.replace(e, newInfo, newBody)
}

// bfLookupKey finds the entry stored under key in a blockfile cache.
func bfLookupKey(cacheDir, key string) (cacheEntry, bool) {
	c, err := openBlockfile(cacheDir, false)
	if err != nil {
		return cacheEntry{}, false
	}
	defer c.close()
	if _, err := c.find(key); err != nil {
		return cacheEntry{}, false
	}
	return cacheEntry{dir: cacheDir, key: key}, true
}

func bfRead(ce cacheEntry) (*entry, error) {
	c, err := openBlockfile(ce.dir, false)
	if err != nil {
		return nil, err
	}
	defer c.close()
	e, err := c.find(ce.key)
	if err != nil {
		return nil, err
	}
	info, body, err := c.streams(e)
	if err != nil {
		return nil, err
	}
	return &entry{body: body, s0: info, enc: encodingOf(info)}, nil
}

// bfStartScripts picks a blockfile cache's start-up scripts as a simple cache's index tells them (startup.go):
// the core, from the imports of the scripts Claude ran last, then the carriers, from those it used since the
// cache got the core and the files the current build names. Each entry keeps when it was last used, in its
// rankings node: all are read (slow).
func bfStartScripts(cacheDir string) []string {
	c, err := openBlockfile(cacheDir, false)
	if err != nil {
		return nil
	}
	defer c.close()
	type script struct {
		e        *bfEntry
		lastUsed int64 // µs since 1601
	}
	var all []script
	c.each(func(e *bfEntry) {
		if claudeScript(keyURL(e.key)) {
			// RankingsNode: last_used@0 last_modified@8 next@16 prev@20 contents@24 dirty@28 self_hash@32
			if node, err := c.readStream(bfAddr(e.u32(8)), 36); err == nil {
				all = append(all, script{e, int64(binary.LittleEndian.Uint64(node))})
			}
		}
	})
	sort.Slice(all, func(i, j int) bool { return all[i].lastUsed > all[j].lastUsed })
	byKey := map[string]*bfEntry{}
	var graph [][]string
	for _, s := range all {
		byKey[s.e.key] = s.e
		if len(graph) < graphScripts && all[0].lastUsed-s.lastUsed <= week {
			if js, err := c.script(s.e); err == nil {
				graph = append(graph, imports(s.e.key, js))
			}
		}
	}
	core := mostImported(graph, func(k string) bool { return byKey[k] != nil })
	made := func(e *bfEntry) time.Time {
		if info, err := c.readStream(e.data(0), e.size(0)); err == nil {
			if t := responseTime(info); !t.IsZero() {
				return t
			}
		}
		return indexTime(int64(e.created()))
	}
	var built time.Time // when the cache got the core: its newest script
	for _, k := range core {
		if t := made(byKey[k]); t.After(built) {
			built = t
		}
	}
	if built.IsZero() {
		return core
	}
	since := built.UnixMicro() + unixEpoch - 30e6 // a little before: what the cache had may run first
	var cands []candidate
	named := map[string]bool{}
	for _, s := range all {
		if s.lastUsed < since {
			break
		}
		e, got := s.e, made(s.e)
		if ofBuild(got, built) {
			if js, err := c.script(e); err == nil {
				for _, n := range namesIn(js) {
					named[n] = true
				}
			}
		}
		if size := int64(e.size(0) + e.size(1)); size <= carrierSize {
			cands = append(cands, candidate{e.key, size, got, func() bool {
				js, err := c.script(e)
				return err == nil && standalone(js)
			}})
		}
	}
	return append(core, carriers(core, built, cands, named)...)
}

// script reads an entry's script, without the badge.
func (c *bfCache) script(e *bfEntry) ([]byte, error) {
	info, body, err := c.streams(e)
	if err != nil {
		return nil, err
	}
	js, err := decode(body, encodingOf(info))
	if err != nil {
		return nil, err
	}
	js, _ = withoutBadge(js)
	return js, nil
}

// keyURL is the URL in a cache key: "1/0/<url>", or "1/0/_dk_<site> <site> <url>" with a split cache. (The
// numbers vary with the request, and other markers than _dk_ may come before the sites; a URL has no spaces.)
func keyURL(key string) string {
	if i := strings.LastIndexByte(key, ' '); i >= 0 {
		return key[i+1:]
	}
	return keyPrefixRE.ReplaceAllLiteralString(key, "")
}

var keyPrefixRE = regexp.MustCompile(`^[0-9]+/[0-9]+/`)

// bfPatchProfile patches a blockfile cache's start-up scripts (entries), keeps the current badge in scripts
// patched before that Claude used in the week before it last ran, and puts the originals of older ones back.
// Returns waiting = some need the badge but their Claude is open; they get it as soon as it quits.
func bfPatchProfile(p profile, entries []cacheEntry, badge []byte) (done []string, waiting bool) {
	todo, old := bfChanges(p, entries, badgeTag(badge))
	if len(todo) == 0 && len(old) == 0 {
		return nil, false
	}
	if p.Running || profileLocked(p.Dir) {
		return nil, len(todo) > 0
	}
	c, err := openBlockfile(p.cache(), true)
	if errors.Is(err, errCacheInUse) {
		return nil, true
	} else if err != nil {
		logf("can't open %s's cache: %v", p.Name, err)
		return nil, false
	}
	defer c.close()
	for _, f := range old {
		var b bfBackup
		raw, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(raw, &b)
		}
		if err == nil {
			_, err = c.unpatch(b.Key, &b)
		}
		if err != nil {
			logf("can't restore %s/%s: %v", p.Name, filepath.Base(f), err)
			continue
		}
		os.Remove(f)
	}
	for _, key := range todo {
		changed, err := c.patch(key, badge, p.backup())
		if err != nil {
			logf("can't patch %s/%s: %v", p.Name, baseName(key), err)
			return done, false // stop at the first error; the next round retries
		} else if changed {
			done = append(done, p.Name+": "+baseName(key))
		}
	}
	return done, false
}

// bfChanges finds what bfPatchProfile changes (reading only): the keys of the start-up scripts (entries)
// and of scripts patched before (each has a backup) that Claude used in the week before it last ran
// them, that lack the current badge (todo); and the backups of the other scripts patched before (old).
func bfChanges(p profile, entries []cacheEntry, tag []byte) (todo, old []string) {
	c, err := openBlockfile(p.cache(), false)
	if err != nil {
		return nil, nil
	}
	defer c.close()
	lacks := func(e *bfEntry) bool {
		info, body, err := c.streams(e)
		if err != nil {
			return false
		}
		js, err := decode(body, encodingOf(info))
		return err == nil && !bytes.Contains(js, tag)
	}
	lastUsed := func(e *bfEntry) int64 {
		if node, err := c.readStream(bfAddr(e.u32(8)), 36); err == nil {
			return int64(binary.LittleEndian.Uint64(node))
		}
		return 0
	}
	current, newest := map[string]bool{}, int64(0)
	for _, ce := range entries {
		current[ce.key] = true
		if e, err := c.find(ce.key); err == nil {
			newest = max(newest, lastUsed(e))
			if lacks(e) {
				todo = append(todo, ce.key)
			}
		}
	}
	for _, f := range bfBackups(p.backup()) {
		var b struct {
			Key string `json:"key"`
		}
		raw, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(raw, &b) != nil || current[b.Key] {
			continue
		}
		e, err := c.find(b.Key)
		switch {
		case errors.Is(err, os.ErrNotExist):
			old = append(old, f) // gone from the cache
		case err != nil || newest == 0:
		case newest-lastUsed(e) > week:
			old = append(old, f)
		case lacks(e):
			todo = append(todo, b.Key)
		}
	}
	return todo, old
}

// bfRestoreProfile puts back every backed-up original, plus any start-up script still carrying a badge.
// Returns waiting = there is something to restore but Claude is open (nothing changes then).
func bfRestoreProfile(p profile) (n int, waiting bool) {
	backups := bfBackups(p.backup())
	var patched []string
	for _, ce := range startupEntries(p.cache()) {
		if e, err := ce.read(); err == nil {
			if js, err := decode(e.body, e.enc); err == nil && bytes.Contains(js, mark) {
				patched = append(patched, ce.key)
			}
		}
	}
	if len(backups) == 0 && len(patched) == 0 {
		return 0, false
	}
	if p.Running || profileLocked(p.Dir) {
		return 0, true
	}
	c, err := openBlockfile(p.cache(), true)
	if errors.Is(err, errCacheInUse) {
		return 0, true
	} else if err != nil {
		logf("can't open %s's cache: %v", p.Name, err)
		return 0, false
	}
	defer c.close()
	restored := map[string]bool{}
	for _, f := range backups {
		var b bfBackup
		raw, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(raw, &b)
		}
		if err == nil {
			var ok bool
			if ok, err = c.unpatch(b.Key, &b); ok {
				n++
			}
			restored[b.Key] = true
		}
		if err != nil {
			logf("can't restore %s/%s: %v", p.Name, filepath.Base(f), err)
			continue // keep the backup for another try
		}
		os.Remove(f)
	}
	for _, k := range patched { // patched without a backup (it was deleted): strip the badge
		if !restored[k] {
			if ok, err := c.unpatch(k, nil); ok {
				n++
			} else if err != nil {
				logf("can't restore %s/%s: %v", p.Name, baseName(k), err)
			}
		}
	}
	return n, false
}
