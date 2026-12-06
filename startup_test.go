package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var le = binary.LittleEndian

// simpleEntry builds a simple-cache entry file: the key, the body (stream 1), the response info (stream 0:
// a pickle around the raw headers) and the key's SHA-256, each stream closed by an EOF record.
func simpleEntry(key string, body []byte, enc string) []byte {
	raw := "HTTP/1.1 200\x00content-type:text/javascript; charset=utf-8\x00content-length:" + strconv.Itoa(len(body)) + "\x00"
	if enc != "" {
		raw += "content-encoding:" + enc + "\x00"
	}
	raw += "cache-control:public,max-age=31536000,immutable\x00\x00"
	s0 := le.AppendUint32(nil, 0)     // pickle payload size, set below
	s0 = le.AppendUint32(s0, 1<<31|3) // flags: extra flags follow; version 3
	s0 = le.AppendUint32(s0, 6)       // extra flags
	s0 = le.AppendUint64(s0, 0)       // request time
	s0 = le.AppendUint64(s0, 0)       // response time (set by fetched)
	s0 = le.AppendUint32(s0, uint32(len(raw)))
	s0 = append(s0, raw...)
	s0 = append(s0, make([]byte, (4-len(raw)%4)%4)...)
	le.PutUint32(s0, uint32(len(s0)-4))

	eof := func(flags uint32, data []byte, size int) []byte {
		o := le.AppendUint64(nil, magicE)
		o = le.AppendUint32(o, flags)
		o = le.AppendUint32(o, 0) // crc (not checked here)
		o = le.AppendUint32(o, uint32(size))
		return le.AppendUint32(o, 0)
	}
	b := le.AppendUint64(nil, magicH)
	b = le.AppendUint32(b, 5) // version
	b = le.AppendUint32(b, uint32(len(key)))
	b = le.AppendUint64(b, 0) // key hash, padding
	b = append(b, key...)
	b = append(b, body...)
	b = append(b, eof(1, body, 0)...)
	b = append(b, s0...)
	sum := sha256.Sum256([]byte(key))
	b = append(b, sum[:]...)
	return append(b, eof(1|2, s0, len(s0))...)
}

// testCache is a Claude folder with a simple cache, for CTX_BADGE_PROFILES.
type testCache struct {
	t         *testing.T
	dir, path string // the Claude folder, its cache
	used      []indexEntry
}

func newTestCache(t *testing.T, root string) *testCache {
	dir := filepath.Join(root, "Claude")
	tc := &testCache{t: t, dir: dir, path: filepath.Join(dir, "Cache", "Cache_Data")}
	for _, d := range []string{tc.path, filepath.Join(dir, "claude-code-sessions")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CTX_BADGE_PROFILES", dir)
	return tc
}

// testKey is the cache key of a script of claude.ai's (name: in its assets folder, or a whole URL), as the
// desktop app's split cache stores it.
func testKey(name string) string {
	if !strings.Contains(name, "://") {
		name = assetBase + name
	}
	return "1/0/_dk_https://claude.ai https://claude.ai " + name
}

// add caches a script, last used ago before now (by the index), and returns its file.
func (tc *testCache) add(name string, js []byte, enc string, ago time.Duration) string {
	key := testKey(name)
	body := js
	if enc == "zstd" {
		body = encode(js, enc)
	}
	path := entryPath(tc.path, key)
	if err := os.WriteFile(path, simpleEntry(key, body, enc), 0o600); err != nil {
		tc.t.Fatal(err)
	}
	tc.used = append(tc.used, indexEntry{keyHash(key), testNow.Add(-ago).UnixMicro() + unixEpoch})
	return path
}

// testNow is when the test cache was last used.
var testNow = time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)

// use marks an asset as last used ago before testNow, as Claude does when it runs it again.
func (tc *testCache) use(name string, ago time.Duration) {
	h := keyHash(testKey(name))
	for i := range tc.used {
		if tc.used[i].hash == h {
			tc.used[i].lastUsed = testNow.Add(-ago).UnixMicro() + unixEpoch
		}
	}
}

// fetched sets when the cache got an entry, ago before testNow: its response time, and its file's time.
func fetched(t *testing.T, path string, ago time.Duration) {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	L, err := split(b)
	if err != nil {
		t.Fatal(err)
	}
	le.PutUint64(b[L.s0Start+20:], uint64(testNow.Add(-ago).UnixMicro()+unixEpoch))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, testNow.Add(-ago), testNow.Add(-ago)); err != nil {
		t.Fatal(err)
	}
}

// writeIndex writes the cache's index, in Chromium's order (by hash), and forgets what was read before.
func (tc *testCache) writeIndex() {
	ents := slices.Clone(tc.used)
	slices.SortFunc(ents, func(a, b indexEntry) int { return int(int64(a.hash>>1) - int64(b.hash>>1)) })
	b := le.AppendUint64(nil, 0) // payload size, crc
	b = le.AppendUint64(b, indexMagic)
	b = le.AppendUint32(b, 9)
	b = le.AppendUint64(b, uint64(len(ents)))
	b = le.AppendUint64(b, 0) // cache size
	b = le.AppendUint32(b, 0) // reason
	for _, e := range ents {
		b = le.AppendUint64(b, e.hash)
		b = le.AppendUint64(b, uint64(e.lastUsed))
		b = le.AppendUint64(b, 4<<8)
	}
	b = le.AppendUint64(b, 0) // last modified
	le.PutUint32(b, uint32(len(b)-8))
	os.MkdirAll(filepath.Dir(indexPath(tc.path)), 0o755)
	if err := os.WriteFile(indexPath(tc.path), b, 0o600); err != nil {
		tc.t.Fatal(err)
	}
	ixMu.Lock()
	delete(ixMemo, tc.path)
	ixMu.Unlock()
}

// coreJS: a script nearly all of claude.ai imports. importsCore: one that imports it, and loads another on demand.
const (
	coreJS      = "const e=\"modulepreload\",t=function(e){return\"/\"+e};export{t};\n//# sourceMappingURL=core.js.map"
	importsCore = "import{t as e}from\"./core-A.js\";const l=()=>import(\"./lazy.js\");export const y=e(1);"
)

// names: the file names of cache keys.
func names(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = baseName(k)
	}
	return out
}

func TestReadIndex(t *testing.T) {
	tc := newTestCache(t, t.TempDir())
	tc.used = []indexEntry{{1, 100}, {2, 300}, {3, 200}}
	tc.writeIndex()
	ents, err := readIndex(indexPath(tc.path))
	if err != nil || !slices.Equal(ents, []indexEntry{{2, 300}, {3, 200}, {1, 100}}) {
		t.Fatalf("got %v, %v: want the most recently used first", ents, err)
	}
	b, _ := os.ReadFile(indexPath(tc.path))
	for name, bad := range map[string][]byte{
		"truncated":    b[:len(b)-8],
		"another file": append(append([]byte{}, b[:8]...), make([]byte, len(b)-8)...),
		"empty":        nil,
	} {
		os.WriteFile(indexPath(tc.path), bad, 0o600)
		if _, err := readIndex(indexPath(tc.path)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestResponseTime(t *testing.T) {
	at := time.Date(2026, 12, 4, 0, 57, 52, 0, time.UTC)
	us := uint64(at.UnixMicro() + unixEpoch)
	extra := le.AppendUint64(le.AppendUint64(le.AppendUint32(le.AppendUint32(le.AppendUint32(nil, 0), 1<<31|3), 6), us-5e6), us)
	plain := le.AppendUint64(le.AppendUint64(le.AppendUint32(le.AppendUint32(nil, 0), 3), us-5e6), us)
	if got := responseTime(extra); !got.Equal(at) {
		t.Errorf("with extra flags: %v", got)
	}
	if got := responseTime(plain); !got.Equal(at) {
		t.Errorf("without: %v", got)
	}
	for _, bad := range [][]byte{nil, plain[:20], make([]byte, 40), bytes.Repeat([]byte{0xff}, 40)} {
		if got := responseTime(bad); !got.IsZero() {
			t.Errorf("% x: %v", bad, got)
		}
	}
}

func TestClaudeScript(t *testing.T) {
	for u, want := range map[string]bool{
		"https://claude.ai/a.js":                     true,
		"https://assets-proxy.anthropic.com/x/b.mjs": true,
		"https://cdn.claude.com/c.js":                true,
		"https://claude.ai/a.css":                    false,
		"http://claude.ai/a.js":                      false,
		"https://notclaude.ai/a.js":                  false,
		"https://claude.ai.example.com/a.js":         false,
		"https://example.com/claude.ai/a.js":         false,
	} {
		if claudeScript(u) != want {
			t.Errorf("claudeScript(%s) = %v", u, !want)
		}
	}
}

// What a module imports, as cache keys with its own key's start: static imports and re-exports, wherever
// they point on Claude's sites; not what it loads on demand, nor other sites' scripts.
func TestImports(t *testing.T) {
	js := `import{a as b}from"./core-A.js";import"./side.js";export*from"../v1/vendor-B.js";` +
		`import x from '/claude-ai/v2/assets/v1/abs.mjs';import{y}from "https://claude.ai/z.js";` +
		`const l=()=>import("./lazy.js");import{q}from"https://cdn.example.com/q.js";import"./style.css";` +
		`import{t}from"./core-A.js";const s="reimport\"./not-one.js\"";`
	var want []string
	for _, n := range []string{"core-A.js", "side.js", "vendor-B.js", "abs.mjs", "https://claude.ai/z.js"} {
		want = append(want, testKey(n))
	}
	if got := imports(testKey("c1-a.js"), []byte(js)); !slices.Equal(got, want) {
		t.Fatalf("imports:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := imports("1/0/https://claude.ai/assets/c.js", []byte(`import"./d.js"`)); !slices.Equal(got, []string{"1/0/https://claude.ai/assets/d.js"}) {
		t.Fatalf("without a split cache: %v", got)
	}
}

// The core is what the scripts Claude ran last import the most, whatever it is called.
func TestCoreFromImports(t *testing.T) {
	root := useTempState(t)
	tc := newTestCache(t, root)
	tc.add("core-A.js", []byte(coreJS), "zstd", 30*time.Second)
	tc.add("vendor-B.js", []byte(coreJS), "dcz", 30*time.Second)
	tc.add("small-C.js", []byte(coreJS), "zstd", 30*time.Second)
	tc.add("lazy.js", []byte(coreJS), "zstd", time.Minute)
	tc.add("https://cdn.example.com/c.js", []byte(coreJS), "", time.Minute)
	// 40 scripts import core-A.js and one the cache doesn't have, 30 vendor-B.js, and 3 small-C.js: too few.
	// They all load lazy.js on demand, and import a script from another site.
	for i := range 40 {
		js := importsCore + `import"./not-cached.js";import{c}from"https://cdn.example.com/c.js";`
		if i < 30 {
			js += `import{v}from"./vendor-B.js";`
		}
		if i < 3 {
			js += `import"./small-C.js";`
		}
		tc.add("c2-"+strconv.Itoa(i)+".js", []byte(js), "zstd", time.Duration(i)*time.Second)
	}
	tc.writeIndex()
	want := []string{"core-A.js", "vendor-B.js"}
	if got := names(startScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("startScripts = %v, want %v", got, want)
	}
	if got := names(knownScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("remembered %v", got)
	}

	// No index: the ones found before. The slow way finds them too, from the scripts the cache got last.
	os.Remove(indexPath(tc.path))
	if got := names(startScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("without the index: %v", got)
	}
	if got := names(scanScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("scanScripts = %v", got)
	}

	// Scripts used over a week before Claude last used the cache don't count.
	tc2 := newTestCache(t, t.TempDir())
	tc2.add("core-A.js", []byte(coreJS), "zstd", 30*24*time.Hour)
	for i := range 5 {
		tc2.add("c2-"+strconv.Itoa(i)+".js", []byte(importsCore), "zstd", 8*24*time.Hour)
	}
	tc2.add("favicon.js", []byte("0"), "", 0)
	tc2.writeIndex()
	if got := startScripts(tc2.path); len(got) != 0 {
		t.Fatalf("startScripts = %v", got)
	}
}

// Besides the core, the badge goes in the scripts Claude still uses that came through an update unchanged (that
// the current build still names), and while there are few, in the standalone scripts of the current build:
// whichever the next build keeps runs it.
func TestCarriers(t *testing.T) {
	root := useTempState(t)
	tc := newTestCache(t, root)
	const day = 24 * time.Hour
	const build = time.Hour // when the cache got the current build, before testNow
	alone := []byte(`function e(e){e.focus()}export{e as t};`)
	sized := func(n int) []byte { return append(bytes.Repeat([]byte(" "), n), alone...) }
	for _, c := range []struct {
		name    string
		js      []byte
		used    time.Duration // before testNow
		fetched time.Duration
	}{
		{"core-A.js", []byte(coreJS), 30 * time.Second, build},
		{"c2-0.js", []byte(importsCore), 0, build},
		{"c2-1.js", []byte(importsCore), 0, build},
		{"c2-2.js", []byte(importsCore), 0, build},
		// The current build's scripts name the files of the build (not imports: they load later, or aren't scripts).
		{"c2-names.js", []byte(`const l=()=>import("./old-2d.js"),m=["old-3d.js","./c-lazy.js","./c-margin.js?v=1",` +
			`"/c-before.js","./c-big.js","./style.css","./c-x.js","./c-y.js"];export{l,m};`), 0, build},
		// Survivors: the cache got them with earlier builds.
		{"old-2d.js", alone, 20 * time.Second, 2 * day},
		{"old-3d.js", []byte(`import"./vendor-Z.js";export const z=1;`), 25 * time.Second, 3 * day}, // needn't be standalone
		{"c-lazy.js", alone, 10 * time.Minute, 4 * day},                                             // run after the start
		{"c-margin.js", alone, build + 20*time.Second, 6 * day},                                     // run just before the core came
		// Not carriers.
		{"c-before.js", alone, 2 * time.Hour, 5 * day},                                        // not run since the build came
		{"c-big.js", sized(300 << 10), 25 * time.Second, 4 * day},                             // too big
		{"style.css", alone, 25 * time.Second, 6 * day},                                       // not a script
		{"https://assets-proxy.anthropic.com/other/c-x.js", alone, 25 * time.Second, 6 * day}, // another folder
		{"https://cdn.example.com/c-y.js", alone, 25 * time.Second, 6 * day},                  // another site
		{"c-junk.js", alone, 25 * time.Second, 6 * day},                                       // the build doesn't name it
		// The current build's: with few survivors, its standalone scripts carry the badge too, the smallest first.
		{"n-big.js", sized(4000), 15 * time.Second, build},
		{"n-small.js", alone, 15 * time.Second, build},
		{"n-mid.js", sized(400), 15 * time.Second, build + 5*time.Minute},                       // got just before the core
		{"n-refs.js", []byte(`const s=["assets/x-1.css"];export{s};`), 15 * time.Second, build}, // names a file
	} {
		fetched(t, tc.add(c.name, c.js, "", c.used), c.fetched)
	}
	tc.writeIndex()
	want := []string{"core-A.js", "c-margin.js", "c-lazy.js", "old-3d.js", "old-2d.js", "n-small.js", "n-mid.js", "n-big.js"}
	if got := names(startScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("startScripts = %v, want %v", got, want)
	}
	os.WriteFile(userBadge, []byte(`console.log("my badge", "./badge.js")`), 0o644) // names a file
	if done, _ := patchAll(0); len(done) != len(want) {
		t.Fatalf("patched %v", done)
	}

	// Patched, they are newer files with the badge, but the cache got them as long ago, and they are as
	// standalone (Context Badge may have restarted and forgotten them).
	os.Remove(knownFile)
	tc.writeIndex()
	if got := names(startScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("after the patch: %v", got)
	}

	// A day later, a build renames the core and the scripts that import it, and drops old-2d.js and c-lazy.js:
	// the badge runs from the others at its first start. The new core gets it, and the scripts the update kept
	// are survivors now; with few of them, the new build's standalone ones carry it too.
	const next = -day // the new build came a day after testNow
	fetched(t, tc.add("core-B.js", []byte(coreJS), "", next-30*time.Second), next)
	for i := range 40 {
		js := strings.ReplaceAll(importsCore, "core-A", "core-B")
		fetched(t, tc.add("c3-"+strconv.Itoa(i)+".js", []byte(js), "", next-time.Minute), next)
	}
	fetched(t, tc.add("m-new.js", alone, "", next-time.Minute), next)
	fetched(t, tc.add("m-names.js", []byte(`export const m=["./old-3d.js","./c-margin.js","./n-small.js",`+
		`"./n-mid.js","./n-big.js"];`), "", next-time.Minute), next)
	for _, n := range []string{"old-3d.js", "c-margin.js", "n-small.js", "n-mid.js", "n-big.js", "old-2d.js"} {
		tc.use(n, next-20*time.Second) // old-2d.js too: Chromium may say so, but the new build doesn't name it
	}
	tc.writeIndex()
	want = []string{"core-B.js", "c-margin.js", "old-3d.js", "n-mid.js", "n-big.js", "n-small.js", "m-new.js"}
	if got := names(startScripts(tc.path)); !slices.Equal(got, want) {
		t.Fatalf("after a new build: %v, want %v", got, want)
	}
}

// The carriers: the survivors the current build names, the oldest first, 32 at most; with fewer than 8, the
// current build's standalone scripts too, the smallest first, up to 32 in all. Whether a script is standalone
// is read only as needed.
func TestCarrierOrder(t *testing.T) {
	core := []string{testKey("core-N.js")}
	named := map[string]bool{}
	for i := range 40 {
		named[fmt.Sprintf("s%02d.js", i)] = true
	}
	named["s-huge.js"] = true
	reads := 0
	cand := func(name string, age time.Duration, size int64, alone bool) candidate {
		return candidate{testKey(name), size, testNow.Add(-age), func() bool { reads++; return alone }}
	}
	survivors := func(n int) (cs []candidate) {
		for i := range n {
			cs = append(cs, cand(fmt.Sprintf("s%02d.js", i), time.Duration(i+1)*time.Hour, 5000, false))
		}
		return cs
	}
	var current []candidate // got with the core; larger as i grows; n00, n03, n06… name other files
	for i := range 60 {
		current = append(current, cand(fmt.Sprintf("n%02d.js", i), 0, int64(4000+10*i), i%3 != 0))
	}
	expect := func(what string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(names(got), want) {
			t.Fatalf("%s: %v\nwant %v", what, names(got), want)
		}
	}
	var want []string
	for i := 39; i >= 8; i-- {
		want = append(want, fmt.Sprintf("s%02d.js", i))
	}
	expect("40 survivors", carriers(core, testNow, append(survivors(40), current...), named), want...)
	expect("8 survivors", carriers(core, testNow, append(survivors(8), current...), named),
		"s07.js", "s06.js", "s05.js", "s04.js", "s03.js", "s02.js", "s01.js", "s00.js")
	delete(named, "s03.js")
	expect("9 named of 10", carriers(core, testNow, append(survivors(10), current...), named),
		"s09.js", "s08.js", "s07.js", "s06.js", "s05.js", "s04.js", "s02.js", "s01.js", "s00.js")
	if reads != 0 {
		t.Fatalf("read %d scripts with enough survivors", reads)
	}

	others := []candidate{
		cand("core-N.js", 0, 100, true),                         // the core itself
		cand("https://cdn.example.com/x.js", 0, 100, true),      // another folder
		cand("n-huge.js", 0, carrierSize+1, true),               // too big
		cand("s-huge.js", 5*24*time.Hour, carrierSize+1, false), // too big
	}
	want = []string{"s01.js", "s00.js"}
	for i := 0; len(want) < 32; i++ {
		if i%3 != 0 {
			want = append(want, fmt.Sprintf("n%02d.js", i))
		}
	}
	expect("2 survivors", carriers(core, testNow, slices.Concat(survivors(2), others, current), named), want...)
	if reads != 45 {
		t.Fatalf("read %d scripts, want the 45 smallest", reads)
	}
}

// A standalone script names no other file: not in an import, an import() or a path in a string.
func TestStandalone(t *testing.T) {
	for js, want := range map[string]bool{
		coreJS: true, // its source map comment isn't a quoted path
		`function e(e){e.focus()}export{e as t};`:                        true,
		`const t="application/json",u="text/css",v="x.json";`:            true,
		`import{t}from"./core-A.js";`:                                    false,
		`const l=()=>import("./lazy.js");`:                               false,
		`new Worker(new URL('./w.mjs',import.meta.url),{type:"module"})`: false,
		"const m=`assets/${n}.js`;":                                      false,
		`const s=["assets/x-1.css"];`:                                    false,
		`fetch(new URL("onig.wasm",import.meta.url))`:                    false,
		`const w="./w.js?worker_file&type=module";`:                      false,
	} {
		if standalone([]byte(js)) != want {
			t.Errorf("standalone(%s) = %v", js, !want)
		}
	}
}

// namesIn finds what its regular expression would, in the order it would.
func TestNamesIn(t *testing.T) {
	re := regexp.MustCompile("[\"'`]([^\"'`\\s]*\\.(?:m?js|css|wasm))(?:\\?[^\"'`\\s]*)?[\"'`]")
	byRE := func(js string) (out []string) {
		for _, m := range re.FindAllStringSubmatch(js, -1) {
			if n := m[1][strings.LastIndexByte(m[1], '/')+1:]; !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
		return out
	}
	for js, want := range map[string]string{
		`import{t}from"./core-A.js";const l=()=>import("./lazy.js");`:    "core-A.js lazy.js",
		`new Worker(new URL('./w.mjs',import.meta.url),{type:"module"})`: "w.mjs",
		"const m=`assets/${n}.js`;":                                      "${n}.js",
		`const s=["assets/x-1.css"],w="./w.js?worker_file&type=module"`:  "x-1.css w.js",
		`fetch(new URL("onig.wasm",import.meta.url))`:                    "onig.wasm",
		`"a.js"b.js"`:                        "a.js", // its quote closed a.js
		`"a.js""b.js","./a.js"`:              "a.js b.js",
		`"a.js?x.js"`:                        "a.js?x.js", // the longest path
		`"a b.js" "a.json" "a.js.map" x.js"`: "",
		`'x "a.css.js" "q?a.js"`:             "a.css.js q?a.js",
		`n="";e.js?a:"b"`:                    ";e.js", // code, not a path: the expression doesn't know
		`"ünï/çødé.js"`:                      "çødé.js",
		"\"a\tb.js\" \".js\"":                ".js",
	} {
		got := strings.Join(namesIn([]byte(js)), " ")
		if got != want || got != strings.Join(byRE(js), " ") {
			t.Errorf("namesIn(%s) = %q, want %q (the expression: %q)", js, got, want, byRE(js))
		}
	}
	parts := []string{`"`, `'`, "`", " ", "\t", ".", "js", "mjs", "css", "wasm", "json", "?", "/", "a", "$", "é", ".js", `.css"`, `".`}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		var b strings.Builder
		for range r.IntN(24) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		js := b.String()
		if got, want := namesIn([]byte(js)), byRE(js); !slices.Equal(got, want) {
			t.Fatalf("namesIn(%q) = %q, the expression %q", js, got, want)
		}
	}
}

// When the cache got an entry, read from the end of its file, with or without the key's SHA-256.
func TestEntryMade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "e_0")
	os.WriteFile(path, simpleEntry(testKey("a.js"), []byte(coreJS), ""), 0o600)
	fetched(t, path, 3*time.Hour)
	if got := entryMade(path); !got.Equal(testNow.Add(-3 * time.Hour)) {
		t.Fatalf("entryMade = %v", got)
	}
	b, _ := os.ReadFile(path)
	L, err := split(b)
	if err != nil {
		t.Fatal(err)
	}
	noSHA := append(slices.Clone(b[:L.eof0-32]), b[L.eof0:]...)
	le.PutUint32(noSHA[len(noSHA)-16:], 1) // flags: crc only
	os.WriteFile(path, noSHA, 0o600)
	if got := entryMade(path); !got.Equal(testNow.Add(-3 * time.Hour)) {
		t.Fatalf("without the SHA-256: %v", got)
	}
	os.WriteFile(path, b[:len(b)-1], 0o600)
	if got := entryMade(path); !got.IsZero() {
		t.Fatalf("truncated: %v", got)
	}
}

func TestPatchAndRestore(t *testing.T) {
	root := useTempState(t)
	tc := newTestCache(t, root)
	core := tc.add("core-A.js", []byte(coreJS), "zstd", time.Minute)
	for i := range 3 {
		tc.add("c2-"+strconv.Itoa(i)+".js", []byte(importsCore), "zstd", 0)
	}
	tc.writeIndex()
	orig, _ := os.ReadFile(core)
	folderTime := testNow.Add(-time.Hour)
	if err := os.Chtimes(tc.path, folderTime, folderTime); err != nil {
		t.Fatal(err)
	}
	keptTime := func(when string) {
		t.Helper()
		if st, err := os.Stat(tc.path); err != nil || !st.ModTime().Equal(folderTime) {
			t.Fatalf("%s, the cache folder's time changed: %v", when, st.ModTime())
		}
		if leftover, _ := filepath.Glob(filepath.Join(tc.path, "*.ctxtmp")); len(leftover) > 0 {
			t.Fatalf("%s: %v", when, leftover)
		}
	}

	if st := claudeState(); st.ready != 1 || !st.pending {
		t.Fatalf("before: %+v", st)
	}
	done, _ := patchAll(0)
	if len(done) != 1 || !strings.HasSuffix(done[0], "core-A.js") {
		t.Fatalf("patched %v", done)
	}
	e, err := readEntry(core)
	if err != nil {
		t.Fatal(err)
	}
	js, err := decode(e.body, e.enc)
	if err != nil || !bytes.HasPrefix(js, []byte(coreJS)) || !bytes.Contains(js, badgeTag(defaultBadge)) {
		t.Fatalf("patched script: %v\n%.200s", err, js)
	}
	if st := claudeState(); st.pending {
		t.Fatalf("after: %+v", st)
	}
	keptTime("patched") // Chromium rebuilds its index from the files when the folder is newer than the index
	if done, _ := patchAll(0); len(done) != 0 {
		t.Fatalf("patched again: %v", done)
	}
	if n, _ := restoreAll(); n != 1 {
		t.Fatalf("restored %d", n)
	}
	if now, _ := os.ReadFile(core); !bytes.Equal(now, orig) {
		t.Fatal("not restored to the original")
	}
	keptTime("restored")
}

// Scripts patched before keep the current badge while Claude still uses them, so an older badge can't run in
// their place, and get their original back once it hasn't used them for a week.
func TestPatchedBefore(t *testing.T) {
	root := useTempState(t)
	tc := newTestCache(t, root)
	const day = 24 * time.Hour
	// build caches a build that Claude ran at (before testNow): its core and n scripts that import it.
	build := func(core string, at time.Duration, n int) (path string, orig []byte) {
		path = tc.add(core+".js", []byte(coreJS), "zstd", at)
		fetched(t, path, at)
		orig, _ = os.ReadFile(path)
		for i := range n {
			js := strings.ReplaceAll(importsCore, "core-A", core)
			fetched(t, tc.add(core+"-"+strconv.Itoa(i)+".js", []byte(js), "zstd", at-time.Second), at)
		}
		tc.writeIndex()
		if done, _ := patchAll(0); len(done) == 0 {
			t.Fatalf("%s: patched nothing", core)
		}
		return path, orig
	}
	has := func(path string, badge []byte) bool {
		e, err := readEntry(path)
		if err != nil {
			return false
		}
		js, err := decode(e.body, e.enc)
		return err == nil && bytes.Contains(js, badgeTag(badge))
	}
	backups := func() []string {
		m, _ := filepath.Glob(filepath.Join(profiles()[0].backup(), "*_0"))
		return m
	}

	// Build B's scripts are all the ones counted: core-A.js isn't core any more, but Claude used it this week.
	a, origA := build("core-A", 10*day, 40)
	b, origB := build("core-B", 9*day, graphScripts)
	if got := names(startScripts(tc.path)); !slices.Equal(got, []string{"core-B.js"}) {
		t.Fatalf("startScripts = %v", got)
	}
	if !has(a, defaultBadge) || !has(b, defaultBadge) || len(backups()) != 2 {
		t.Fatalf("a %v, b %v, backups %v", has(a, defaultBadge), has(b, defaultBadge), backups())
	}
	mine := []byte("console.log('my badge')")
	os.WriteFile(userBadge, mine, 0o644)
	patchAll(0)
	if !has(a, mine) || !has(b, mine) {
		t.Fatalf("with a new badge: a %v, b %v", has(a, mine), has(b, mine))
	}

	c, _ := build("core-C", 0, 40)
	if now, _ := os.ReadFile(a); !bytes.Equal(now, origA) {
		t.Fatal("core-A.js, unused for 10 days, still has the badge")
	}
	if now, _ := os.ReadFile(b); !bytes.Equal(now, origB) {
		t.Fatal("core-B.js, unused for 9 days, still has the badge")
	}
	if !has(c, mine) || len(backups()) != 1 {
		t.Fatalf("core-C: %v, backups %v", has(c, mine), backups())
	}
}

// A dcz response is cached decoded: the badge is appended as is, and the header stays.
func TestPatchDictionaryCompressed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "entry_0")
	os.WriteFile(path, simpleEntry(testKey("core-x.js"), []byte(coreJS), "dcz"), 0o600)
	if changed, err := patchSimple(path, defaultBadge, filepath.Join(dir, "backup")); !changed || err != nil {
		t.Fatalf("changed %v, %v", changed, err)
	}
	e, err := readEntry(path)
	if err != nil {
		t.Fatal(err)
	}
	if e.enc != "dcz" || !bytes.HasPrefix(e.body, []byte(coreJS)) || !bytes.Contains(e.body, badgeTag(defaultBadge)) {
		t.Fatalf("enc %q, body %.120q", e.enc, e.body)
	}
	if !bytes.Contains(e.s0, []byte("\x00content-length:"+strconv.Itoa(len(e.body))+"\x00")) {
		t.Fatal("content-length not updated")
	}
}

// The badge runs once, in the top window, when the page has a body, and nothing it does can break the
// script it rides on: nearly all of claude.ai imports the core. In a worker it does nothing.
func TestInjection(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	dir := t.TempDir()
	for name, badge := range map[string]string{
		"probe.mjs": "globalThis.ran = (globalThis.ran ?? 0) + 1; // a last line without a newline",
		"boom.mjs":  "throw new Error('boom')",
		"real.mjs":  string(defaultBadge),
	} {
		js, _, _ := withBadge([]byte(coreJS), []byte(badge))
		os.WriteFile(filepath.Join(dir, name), js, 0o644)
	}
	if out, err := exec.Command(node, "--check", filepath.Join(dir, "real.mjs")).CombinedOutput(); err != nil {
		t.Fatalf("the built-in badge doesn't parse as part of a module: %v\n%s", err, out)
	}
	runner := `
const handlers = [], warned = [];
globalThis.window = globalThis;
globalThis.top = globalThis;
globalThis.document = { body: null, addEventListener: (type, fn) => handlers.push([type, fn]) };
console.warn = (...a) => warned.push(a.join(' '));
const check = (ok, what) => { if (!ok) { console.log(what); process.exit(1); } };

const mod = await import('./probe.mjs');
check(mod.t?.('x') === '/x', 'the script lost its export');
check(!globalThis.ran, 'ran before the page had a body');
check(handlers.length === 1 && handlers[0][0] === 'DOMContentLoaded', 'did not wait for the body');
document.body = {};
handlers[0][1]();
check(globalThis.ran === 1, 'did not run once the body came');
await import('./probe.mjs?another-script-with-the-badge');
check(globalThis.ran === 1, 'ran again from another script of the same page');

globalThis.__ctxBadgeStarted = 0; // a new page, which has a body already
await import('./probe.mjs?with-a-body');
check(globalThis.ran === 2, 'did not run right away with a body');
globalThis.__ctxBadgeStarted = 0;
globalThis.top = {};
await import('./probe.mjs?in-a-frame');
check(globalThis.ran === 2 && !globalThis.__ctxBadgeStarted, 'ran in a frame');
globalThis.top = globalThis;
const boom = await import('./boom.mjs');
check(boom.t?.('y') === '/y' && warned.some(w => w.includes('boom')), 'an error in the badge got out');

delete globalThis.window; // a worker
globalThis.__ctxBadgeStarted = 0;
const n = warned.length;
const w = await import('./probe.mjs?in-a-worker');
check(w.t?.('z') === '/z' && globalThis.ran === 2 && warned.length === n, 'ran or warned in a worker');
console.log('ok');
`
	os.WriteFile(filepath.Join(dir, "runner.mjs"), []byte(runner), 0o644)
	cmd := exec.Command(node, "runner.mjs")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v: %s", err, out)
	}
}

// Only a badge in Claude counts as Claude showing it: its requests come from claude.ai, with an Origin.
func TestBadgeAskedNeedsOrigin(t *testing.T) {
	useTempState(t)
	lastBadgeHit.Store(0)
	lastRulesHit.Store(0)
	if w := request("GET", "/badge", "127.0.0.1:47821", nil, ""); w.Code != 200 || lastBadgeHit.Load() != 0 || lastRulesHit.Load() != 0 {
		t.Fatalf("a request without an Origin counted (%d)", w.Code)
	}
	handleSessions(httptest.NewRecorder(), httptest.NewRequest("GET", "/sessions", nil))
	if lastBadgeHit.Load() != 0 {
		t.Fatal("ctx-badge status counted")
	}
	request("GET", "/badge", "127.0.0.1:47821", map[string]string{"Origin": "https://claude.ai"}, "")
	if lastBadgeHit.Load() == 0 || lastRulesHit.Load() == 0 {
		t.Fatal("the badge's request didn't count")
	}
}

// A session's last reply in the main conversation gives the context's size and when the prompt cache was
// used; the latest reply that wrote to the cache gives how long it lasts.
func TestLastUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	reply := func(at string, sidechain bool, h, m int) string {
		return fmt.Sprintf(`{"type":"assistant","isSidechain":%v,"timestamp":%q,"message":{"usage":{"input_tokens":2,`+
			`"cache_read_input_tokens":1000,"cache_creation_input_tokens":%d,"output_tokens":40,`+
			`"cache_creation":{"ephemeral_1h_input_tokens":%d,"ephemeral_5m_input_tokens":%d}}}}`, sidechain, at, h+m, h, m)
	}
	write := func(rows ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(what string, tokens, ttl int, at string) {
		t.Helper()
		u := lastUsage(path)
		want, _ := time.Parse(time.RFC3339, at)
		if u.tokens == nil || *u.tokens != tokens || u.ttl != ttl || u.at != want.UnixMilli() {
			t.Fatalf("%s: tokens %v, ttl %d, at %d; want %d, %d, %s", what, u.tokens, u.ttl, u.at, tokens, ttl, at)
		}
	}
	user := `{"type":"user","timestamp":"2026-12-06T10:00:30Z","message":{"role":"user","content":"hi"}}`
	write(reply("2026-12-06T10:00:00Z", false, 500, 0), user,
		reply("2026-12-06T10:01:00Z", true, 0, 300), // a subagent's: not the session's cache
		reply("2026-12-06T10:02:00Z", false, 0, 0))  // all of it cached: says nothing of how long
	expect("an hour", 1042, 60, "2026-12-06T10:02:00Z")

	write(reply("2026-12-06T10:00:00Z", false, 500, 0), reply("2026-12-06T10:03:00Z", false, 0, 80))
	expect("5 minutes (an API key)", 1122, 5, "2026-12-06T10:03:00Z")
	write(reply("2026-12-06T10:03:00Z", false, 100, 300))
	expect("mostly 5 minutes", 1442, 5, "2026-12-06T10:03:00Z")

	// An older Claude Code doesn't say how long: unknown, and the badge assumes an hour.
	write(reply("2026-12-06T10:00:00Z", false, 0, 80), `{"type":"assistant","timestamp":"2026-12-06T10:04:00Z",`+
		`"message":{"usage":{"input_tokens":2,"cache_read_input_tokens":1000,"cache_creation_input_tokens":20,"output_tokens":40}}}`)
	at := time.Date(2026, 12, 6, 10, 4, 0, 0, time.UTC).UnixMilli()
	if u := lastUsage(path); u.tokens == nil || *u.tokens != 1062 || u.ttl != 0 || u.at != at {
		t.Fatalf("older Claude Code: %+v", u)
	}
	write(reply("at ten", false, 500, 0)) // a time it can't read
	if u := lastUsage(path); u.tokens == nil || *u.tokens != 1542 || u.ttl != 60 || u.at != 0 {
		t.Fatalf("no time: %+v", u)
	}
}
