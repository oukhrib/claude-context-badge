package main

// Which scripts get the badge.
//
// The badge goes at the end of scripts claude.ai runs as it starts, in each Claude app's web cache. Claude
// doesn't keep its page on disk (it downloads it at every start), and each build renames nearly every
// script, so nothing here goes by a script's name. The badge rides on several, and runs from whichever
// runs first:
//
//   - the core: the scripts most of the others import. claude.ai is a set of JavaScript modules that import
//     each other, and the ones nearly all of them import run as it starts, before the app does. Whatever a
//     build calls them and however it splits its code, they are found again from the imports of the
//     scripts Claude ran last.
//   - the carriers, for when a build renames the core: the scripts Claude still uses that came through an
//     earlier update unchanged (survivors), up to 32. A build renames a script when its code changes, or a
//     file it names is renamed, so most scripts get a new name with each build; these most likely keep theirs
//     through the next one too, and the badge runs from them at its first start (its core gets the badge for
//     the next). When an update leaves few survivors, the scripts of the current build that name no other
//     file (standalone) carry it too: they get a new name only when their own code changes.
//   - index-*.js: the entry script of older builds, named in the page they left in the cache (pageNames).
//
// Only scripts from Claude's own sites (claude.ai, claude.com, anthropic.com and their subdomains) get it,
// and the carriers come from the core's folders. Some carriers are workers' scripts: the badge does nothing
// there.
//
// A simple cache (macOS, Linux) keeps an index of when each entry was last used: the scripts Claude ran
// last, and those it used since it got the core, are found there. A blockfile cache (Windows) keeps that time
// with each entry, so all its entries are read (slow), once after each time its Claude ran. What was found
// is kept in start-scripts.json, for when the cache can't tell.

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── Claude's scripts and what they import ───────────────────────────────────────────────────────────────

// claudeSites: the sites whose scripts may get the badge, with their subdomains.
var claudeSites = []string{"claude.ai", "claude.com", "anthropic.com"}

// claudeScript: the URL of a script from one of Claude's own sites.
func claudeScript(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || !(strings.HasSuffix(p.Path, ".js") || strings.HasSuffix(p.Path, ".mjs")) {
		return false
	}
	host := p.Hostname()
	for _, s := range claudeSites {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

// importRE finds a module's static imports: import … from "…", import "…", export … from "…". Those run
// before the module does, every time it runs. import("…") loads code later, on demand: not those.
var importRE = regexp.MustCompile(`(?:\bfrom|\bimport)\s*["']([^"'\s]+\.m?js)["']`)

// imports: the cache keys of the scripts of Claude's that a script (cached under key) imports. They are
// fetched for the same page as the script, so their keys start as its own does (with a split cache, that
// part names the page's site).
func imports(key string, js []byte) []string {
	u := keyURL(key)
	base, err := url.Parse(u)
	if err != nil {
		return nil
	}
	prefix := key[:len(key)-len(u)]
	var out []string
	for _, m := range importRE.FindAllSubmatch(js, -1) {
		ref, err := url.Parse(string(m[1]))
		if err != nil {
			continue
		}
		if t := base.ResolveReference(ref).String(); claudeScript(t) && !slices.Contains(out, prefix+t) {
			out = append(out, prefix+t)
		}
	}
	return out
}

const (
	graphScripts = 100 // the scripts Claude ran last whose imports are counted
	coreScripts  = 3   // the most imported ones, which get the badge
)

// mostImported picks the core from the imports of scripts (each one's, as cache keys): those the most of
// them import (at least 3, and a tenth of them), most imported first, that the cache has (has).
func mostImported(graph [][]string, has func(key string) bool) []string {
	count := map[string]int{}
	for _, imps := range graph {
		for _, k := range imps {
			count[k]++
		}
	}
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if count[keys[i]] != count[keys[j]] {
			return count[keys[i]] > count[keys[j]]
		}
		return keys[i] < keys[j]
	})
	least := max(3, (len(graph)+9)/10)
	var core []string
	for _, k := range keys {
		if count[k] < least || len(core) == coreScripts {
			break
		}
		if has(k) {
			core = append(core, k)
		}
	}
	return core
}

// standalone: the script names no other file. A build renames a script when its code changes, or when a file
// it names is renamed (its code then changes too): a standalone one only when its own code does.
func standalone(js []byte) bool { return len(namesIn(js)) == 0 }

// namesIn: the names (each path's last part) of the files a script names: where it quotes a path to a script,
// style sheet or WebAssembly module, imported or not, maybe with a query. It finds what this would, a
// regular expression about 40 times slower (a build's scripts are some 45 MB):
//
//	["'`]([^"'`\s]*\.(?:m?js|css|wasm))(?:\?[^"'`\s]*)?["'`]
func namesIn(js []byte) []string {
	var out []string
	seen := map[string]bool{}
	from := 0 // a quote before this closed a path already
	for i := 0; i < len(js); {
		d := bytes.IndexByte(js[i:], '.')
		if d < 0 {
			break
		}
		d += i
		i = d + 1
		e := extEnd(js, d)
		if e < 0 || e < len(js) && !isQuote(js[e]) && js[e] != '?' {
			continue
		}
		o, c := d-1, e // the quotes around it, with no space between
		for o >= from && !isQuote(js[o]) && !isSpace(js[o]) {
			o--
		}
		for c < len(js) && !isQuote(js[c]) && !isSpace(js[c]) {
			c++
		}
		if o < from || !isQuote(js[o]) || c == len(js) || !isQuote(js[c]) {
			continue
		}
		path := js[o+1 : c] // the longest part that ends with an extension, then with the quote or a query
		for q := len(path); q >= 0; q = bytes.LastIndexByte(path[:q], '?') {
			if extLen(path[:q]) > 0 {
				path = path[:q]
				break
			}
		}
		if n := string(path[bytes.LastIndexByte(path, '/')+1:]); !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
		from, i = c+1, c+1
	}
	return out
}

func isQuote(c byte) bool { return c == '"' || c == '\'' || c == '`' }
func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r' } // as \s

// extEnd: where the extension of a file a build names ends, for one that starts at js[d] (its dot), or -1.
func extEnd(js []byte, d int) int {
	if d < 0 || d >= len(js) || js[d] != '.' {
		return -1
	}
	for _, x := range [...]string{".js", ".mjs", ".css", ".wasm"} {
		if len(js)-d >= len(x) && string(js[d:d+len(x)]) == x {
			return d + len(x)
		}
	}
	return -1
}

// extLen: the length of the extension b ends with (with its dot), or 0.
func extLen(b []byte) int {
	for _, x := range [...]string{".mjs", ".wasm", ".css", ".js"} {
		if bytes.HasSuffix(b, []byte(x)) {
			return len(x)
		}
	}
	return 0
}

// ofBuild: the cache got a script (made) with the build it got at built, or later: not from an earlier build.
// A build's scripts come within minutes of each other.
func ofBuild(made, built time.Time) bool { return !made.Before(built.Add(-10 * time.Minute)) }

const (
	maxCarriers  = 32        // scripts that carry the badge besides the core, at most
	fewSurvivors = 8         // with fewer survivors than this, standalone scripts of the current build carry it too
	carrierSize  = 256 << 10 // the largest cache entry that may carry it (bytes)
)

// candidate: a script Claude used since the cache got its current build, the size of its cache entry, when
// the cache got it, and whether it is standalone (read only if needed).
type candidate struct {
	key        string
	size       int64
	made       time.Time
	standalone func() bool
}

// responseTime: when the cache got a response, from its response info (stream 0, an HttpResponseInfo
// pickle: payload size, flags, extra flags if flags has bit 31, request time, response time). Adding the
// badge keeps it, unlike the file's time. Zero if it doesn't look like one.
func responseTime(s0 []byte) time.Time {
	off := 8
	if len(s0) >= 8 && le32(s0[4:])&(1<<31) != 0 {
		off += 4
	}
	off += 8 // the request time
	if off+8 > len(s0) {
		return time.Time{}
	}
	t := indexTime(int64(binary.LittleEndian.Uint64(s0[off:])))
	if t.Year() < 2020 || t.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}
	}
	return t
}

// carriers picks the scripts that carry the badge besides the core, in case Claude's next build renames the
// core, from those Claude used since the cache got the current one (built) (cands), in the core's folders:
// the survivors first, from earlier builds, that the current build still names (named, by file name): they
// came through an update unchanged, and most likely come through the next one too. The oldest first: they
// came through the most. When there are few, the standalone scripts of the current build too, the smallest
// first. (The cache's last-use times can be off: Chromium sometimes rebuilds them from the files' access
// times, when an older script may look used. A file the current build names is part of it.)
func carriers(core []string, built time.Time, cands []candidate, named map[string]bool) []string {
	dirs := map[string]bool{}
	for _, k := range core {
		dirs[dirOf(k)] = true
	}
	var survivors, current []candidate
	for _, c := range cands {
		switch {
		case !dirs[dirOf(c.key)] || slices.Contains(core, c.key) || c.size > carrierSize:
		case ofBuild(c.made, built):
			current = append(current, c)
		case named[baseName(c.key)]:
			survivors = append(survivors, c)
		}
	}
	slices.SortFunc(survivors, func(a, b candidate) int {
		return cmp.Or(a.made.Compare(b.made), strings.Compare(a.key, b.key))
	})
	slices.SortFunc(current, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.size, b.size), strings.Compare(a.key, b.key))
	})
	var out []string
	for _, c := range survivors {
		if len(out) == maxCarriers {
			return out
		}
		out = append(out, c.key)
	}
	if len(out) >= fewSurvivors {
		return out
	}
	for _, c := range current {
		if len(out) == maxCarriers {
			break
		}
		if c.standalone() {
			out = append(out, c.key)
		}
	}
	return out
}

// dirOf: a cache key up to its URL's last "/", which tells the site and folder.
func dirOf(key string) string { return key[:strings.LastIndexByte(key, '/')+1] }

// keyNames: the file names of cache keys, for logs.
func keyNames(keys []string) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = baseName(k)
	}
	return strings.Join(names, ", ")
}

// ── The simple cache's index ────────────────────────────────────────────────────────────────────────────
//
// index-dir/the-real-index, which Chromium rewrites about 20 s after it last used the cache, and as it quits:
//
//	pickle header (u32 payload size, u32 crc) | u64 magic | u32 version | u64 entry count | u64 cache size |
//	u32 reason | entries: u64 hash (the entry's file name), i64 last used (µs since 1601), u64 size | i64 mtime

const (
	indexMagic uint64 = 0x656e74657220796f
	unixEpoch         = 11_644_473_600e6 // µs from 1601 to 1970
	week              = 7 * 24 * 3600e6  // µs
)

type indexEntry struct {
	hash     uint64
	lastUsed int64 // µs since 1601
}

func indexPath(cacheDir string) string { return filepath.Join(cacheDir, "index-dir", "the-real-index") }

// readIndex returns a simple cache's entries, most recently used first.
func readIndex(path string) ([]indexEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 48 || binary.LittleEndian.Uint64(b[8:]) != indexMagic {
		return nil, errors.New("not a simple cache index")
	}
	n := binary.LittleEndian.Uint64(b[20:])
	if n > uint64(len(b))/24 || 40+24*int(n)+8 != len(b) {
		return nil, fmt.Errorf("unknown index layout (version %d)", le32(b[16:]))
	}
	out := make([]indexEntry, n)
	for i := range out {
		e := b[40+24*i:]
		out[i] = indexEntry{binary.LittleEndian.Uint64(e), int64(binary.LittleEndian.Uint64(e[8:]))}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lastUsed > out[j].lastUsed })
	return out, nil
}

// indexTime converts a time of the index (µs since 1601).
func indexTime(t int64) time.Time { return time.UnixMicro(t - unixEpoch) }

// entryKey reads a simple-cache entry's key; "" for a key too long to be one of claude.ai's assets.
// ok = false: there is no such entry (yet).
func entryKey(path string) (key string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	head := make([]byte, 24+512)
	n, _ := io.ReadFull(f, head)
	if n < 24 || binary.LittleEndian.Uint64(head) != magicH {
		return "", false
	}
	if k := int(binary.LittleEndian.Uint32(head[12:])); 24+k <= n {
		return string(head[24 : 24+k]), true
	}
	return "", true
}

// entryInfo is what a simple-cache entry tells: its key if it is a script of Claude's, the size of its
// file, and (once read) when the cache got it, what it imports and whether it is standalone. Entries don't
// change, apart from the badge (which isn't counted), so each is read once.
type entryInfo struct {
	key       string // "": not a script of Claude's
	size      int64
	mtime     time.Time // its file's time when first seen, in case made can't be read
	made      time.Time
	imps      []string
	names     []string // the files it names (namesIn)
	alone     bool     // standalone
	impsRead  bool
	namesRead bool // names and alone were read
}

// What info reads besides an entry's key and size.
const (
	needImports = 1 << iota
	needNames   // the files it names, and whether it is standalone
	needMade
)

type indexMemo struct {
	mod   time.Time // the index this was read from
	size  int64
	ents  []indexEntry
	keys  []string
	infos map[uint64]entryInfo // by hash
}

var (
	ixMu   sync.Mutex
	ixMemo = map[string]*indexMemo{}
)

// info returns what an entry tells, reading what the memo lacks (need: what to read besides its key and
// size). ok = false: the entry isn't there, or is still being written.
func (m *indexMemo) info(cacheDir string, hash uint64, need int, touched map[uint64]bool) (in entryInfo, ok bool) {
	path := entryFile(cacheDir, hash)
	if in, ok = m.infos[hash]; !ok {
		key, exists := entryKey(path)
		st, err := os.Stat(path)
		if !exists || err != nil {
			return in, false
		}
		if !claudeScript(keyURL(key)) {
			key = ""
		}
		in = entryInfo{key: key, size: st.Size(), mtime: st.ModTime()}
	}
	imps, names := need&needImports != 0 && !in.impsRead, need&needNames != 0 && !in.namesRead
	if in.key != "" && (imps || names) {
		e, err := readEntry(path)
		if err != nil {
			return in, false
		}
		if js, err := decode(e.body, e.enc); err == nil {
			js, _ = withoutBadge(js)
			if imps {
				in.imps = imports(in.key, js)
			}
			if names {
				in.names = namesIn(js)
				in.alone = len(in.names) == 0
			}
		}
		in.impsRead, in.namesRead = in.impsRead || imps, in.namesRead || names
		if in.made.IsZero() {
			in.made = responseTime(e.s0)
		}
	}
	if in.key != "" && need&needMade != 0 && in.made.IsZero() {
		if in.made = entryMade(path); in.made.IsZero() {
			in.made = in.mtime
		}
	}
	m.infos[hash], touched[hash] = in, true
	return in, true
}

// entryMade reads when the cache got a simple-cache entry (responseTime) from the end of its file, without
// the rest: … | stream 0 | SHA-256 of the key (if flags has bit 1) | EOF (magic, flags, crc, stream 0's size, pad).
func entryMade(path string) time.Time {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < 24+24+24 {
		return time.Time{}
	}
	eof := make([]byte, 24)
	if _, err := f.ReadAt(eof, st.Size()-24); err != nil || !bytes.Equal(eof[:8], magicEB) {
		return time.Time{}
	}
	end := st.Size() - 24
	if le32(eof[8:])&2 != 0 {
		end -= 32
	}
	size0 := int64(le32(eof[16:]))
	if end-size0 < 24 {
		return time.Time{}
	}
	s0 := make([]byte, min(size0, 64))
	if _, err := f.ReadAt(s0, end-size0); err != nil {
		return time.Time{}
	}
	return responseTime(s0)
}

// pick finds a simple cache's start-up scripts in its index: the core, from the imports of the scripts
// Claude ran last (in the week before its last use of the cache: 100 of them, or the first 3000 entries),
// then the carriers, from the scripts it used since the cache got the core (the first 10,000 entries) and
// the files the current build's scripts among them name.
func (m *indexMemo) pick(cacheDir string, ents []indexEntry) []string {
	touched := map[uint64]bool{}
	defer func() {
		for h := range m.infos {
			if !touched[h] {
				delete(m.infos, h)
			}
		}
	}()
	var graph [][]string
	for i, e := range ents {
		if i == 3000 || len(graph) == graphScripts || ents[0].lastUsed-e.lastUsed > week {
			break
		}
		if in, ok := m.info(cacheDir, e.hash, needImports|needNames, touched); ok && in.key != "" {
			graph = append(graph, in.imps)
		}
	}
	core := mostImported(graph, func(k string) bool { _, ok := lookupKey(cacheDir, k); return ok })
	var built time.Time // when the cache got the core: its newest script
	for _, k := range core {
		if in, ok := m.info(cacheDir, keyHash(k), needMade, touched); ok && in.made.After(built) {
			built = in.made
		}
	}
	if built.IsZero() {
		return core
	}
	since := built.UnixMicro() + unixEpoch - 30e6 // a little before: what the cache had may run first
	var cands []candidate
	named := map[string]bool{}
	for i, e := range ents {
		if i == 10000 || e.lastUsed < since {
			break
		}
		in, ok := m.info(cacheDir, e.hash, needMade, touched)
		if !ok || in.key == "" {
			continue
		}
		if ofBuild(in.made, built) {
			if in, ok := m.info(cacheDir, e.hash, needNames, touched); ok {
				for _, n := range in.names {
					named[n] = true
				}
			}
		}
		if in.size <= carrierSize {
			h := e.hash
			cands = append(cands, candidate{in.key, in.size, in.made, func() bool {
				in, ok := m.info(cacheDir, h, needNames, touched)
				return ok && in.alone
			}})
		}
	}
	return append(core, carriers(core, built, cands, named)...)
}

// ── The scripts of a cache ──────────────────────────────────────────────────────────────────────────────

// startScripts returns the scripts that get the badge in a cache (besides an older build's index-*.js),
// as cache keys, the core first. A simple cache: what its index tells, read again only when it changes.
// A blockfile cache, or when the index tells nothing: the scripts found before.
func startScripts(cacheDir string) []string {
	if isBlockfile(cacheDir) {
		return knownScripts(cacheDir)
	}
	path := indexPath(cacheDir)
	st, err := os.Stat(path)
	if err != nil {
		return knownScripts(cacheDir)
	}
	ixMu.Lock()
	defer ixMu.Unlock()
	m := ixMemo[cacheDir]
	if m == nil || !m.mod.Equal(st.ModTime()) || m.size != st.Size() {
		if m == nil {
			m = &indexMemo{infos: map[uint64]entryInfo{}}
			ixMemo[cacheDir] = m
		}
		m.mod, m.size, m.ents, m.keys = st.ModTime(), st.Size(), nil, nil
		if ents, err := readIndex(path); err == nil && len(ents) > 0 {
			m.ents = ents
			if m.keys = m.pick(cacheDir, ents); len(m.keys) > 0 {
				remember(cacheDir, m.keys)
			}
		}
	}
	if len(m.keys) == 0 {
		return knownScripts(cacheDir)
	}
	return m.keys
}

// patchedBefore sorts the scripts of a simple cache that got the badge before (each has a backup) and aren't
// start-up scripts now (current): ones Claude used in the week before it last used the cache keep the
// current badge (keep), so an older one can't run in its place; the others get their original back (old:
// their backups). Nothing while the index can't tell.
func patchedBefore(p profile, current []cacheEntry) (keep []cacheEntry, old []string) {
	backups, _ := filepath.Glob(filepath.Join(p.backup(), "*_0"))
	if len(backups) == 0 {
		return nil, nil
	}
	ixMu.Lock()
	var ents []indexEntry
	if m := ixMemo[p.cache()]; m != nil {
		ents = m.ents
	}
	ixMu.Unlock()
	if len(ents) == 0 {
		return nil, nil
	}
	for _, b := range backups {
		name := filepath.Base(b)
		h, err := strconv.ParseUint(strings.TrimSuffix(name, "_0"), 16, 64)
		if err != nil || slices.ContainsFunc(current, func(ce cacheEntry) bool { return filepath.Base(ce.path) == name }) {
			continue
		}
		path := filepath.Join(p.cache(), name)
		key, ok := entryKey(path)
		if !ok || key == "" {
			old = append(old, b) // gone from the cache
			continue
		}
		var used int64
		for _, e := range ents {
			if e.hash == h {
				used = e.lastUsed
				break
			}
		}
		if ents[0].lastUsed-used <= week {
			keep = append(keep, cacheEntry{dir: p.cache(), key: key, path: path})
		} else {
			old = append(old, b)
		}
	}
	return keep, old
}

// putBack puts a simple-cache entry's original back from its backup, if it still carries a badge, and
// drops the backup. Returns true if it put it back.
func putBack(cacheDir, backup string) bool {
	defer os.Remove(backup)
	dst := filepath.Join(cacheDir, filepath.Base(backup))
	e, err := readEntry(dst)
	if err != nil {
		return false
	}
	if js, err := decode(e.body, e.enc); err != nil || !bytes.Contains(js, mark) {
		return false
	}
	return restoreEntry(backup, dst) == nil
}

var (
	knownFile = filepath.Join(stateDir, "start-scripts.json") // {cache folder: [cache keys]}
	fbMu      sync.Mutex
	lastScan  = map[string]time.Time{}
	ranSince  = map[string]bool{} // a blockfile cache's Claude ran since its last scan
)

func loadKnown() map[string][]string {
	m := map[string][]string{}
	if b, err := os.ReadFile(knownFile); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// knownScripts: the scripts found before in a cache, that it still has.
func knownScripts(cacheDir string) []string {
	fbMu.Lock()
	keys := loadKnown()[cacheDir]
	fbMu.Unlock()
	return slices.DeleteFunc(keys, func(k string) bool { _, ok := lookupKey(cacheDir, k); return !ok })
}

func remember(cacheDir string, keys []string) {
	fbMu.Lock()
	defer fbMu.Unlock()
	m := loadKnown()
	if slices.Equal(m[cacheDir], keys) {
		return
	}
	m[cacheDir] = keys
	if b, err := json.Marshal(m); err == nil {
		writeAtomic(knownFile, b, 0o644)
	}
}

// findScripts reads a whole cache (slow) where startScripts can't tell: a blockfile cache once after each
// time its Claude ran, once it's closed; any cache where nothing else found a script, at most every 30
// minutes. Returns true if it found ones it didn't know. Only the app's loop and `patch` run this.
func findScripts() (found bool) {
	for _, p := range profiles() {
		c := p.cache()
		bf, open := isBlockfile(c), p.Running || profileLocked(p.Dir)
		fbMu.Lock()
		if open {
			ranSince[c] = true
		}
		last, ran := lastScan[c], ranSince[c] || lastScan[c].IsZero()
		fbMu.Unlock()
		if !(bf && ran && !open) && (time.Since(last) < 30*time.Minute || len(startupEntries(c)) > 0) {
			continue
		}
		fbMu.Lock()
		lastScan[c], ranSince[c] = time.Now(), false
		fbMu.Unlock()
		start := time.Now()
		keys := scanScripts(c)
		logf("read %s's cache for the scripts claude.ai starts with in %s: %s", p.Name, time.Since(start).Round(time.Millisecond), keyNames(keys))
		if len(keys) > 0 && !slices.Equal(keys, knownScripts(c)) {
			remember(c, keys)
			found = true
		}
	}
	return found
}

// scanScripts picks a cache's start-up scripts by reading all its entries (slow).
func scanScripts(cacheDir string) []string {
	if isBlockfile(cacheDir) {
		return bfStartScripts(cacheDir)
	}
	return simpleScan(cacheDir)
}

// simpleScan finds the core of a simple cache whose index tells nothing, from the imports of the scripts it
// stored last: the time of the last use isn't known, so not the long-lived ones.
func simpleScan(cacheDir string) []string {
	type file struct {
		key, path string
		mod       time.Time
	}
	var files []file
	paths, _ := filepath.Glob(filepath.Join(cacheDir, "*_0"))
	for _, p := range paths {
		if key, _ := entryKey(p); key != "" && claudeScript(keyURL(key)) {
			if st, err := os.Stat(p); err == nil {
				files = append(files, file{key, p, st.ModTime()})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	has := map[string]bool{}
	var graph [][]string
	for _, f := range files {
		has[f.key] = true
		if len(graph) < graphScripts {
			if e, err := readEntry(f.path); err == nil {
				if js, err := decode(e.body, e.enc); err == nil {
					graph = append(graph, imports(f.key, js))
				}
			}
		}
	}
	return mostImported(graph, func(k string) bool { return has[k] })
}
