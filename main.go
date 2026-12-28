// claude-ctx-badge: shows each Claude desktop sidebar session's context size and idle time.
//
//	ctx-badge install     copy itself to ~/.claude-ctx-badge, start at login, add the badge to Claude
//	ctx-badge uninstall   put Claude's original file back and remove everything
//	ctx-badge serve       helper on 127.0.0.1:47821 + keeps the badge patched in (what the login agent runs)
//	ctx-badge patch       patch Claude's start-up script now (turns auto-patching back on)
//	ctx-badge restore     put Claude's original file back and stop auto-patching
//	ctx-badge status      show what is patched
//	ctx-badge version     print the version
//	ctx-badge edit        open your own copy of the badge's code (~/.claude-ctx-badge/badge.js)
//
// How: GET /badge returns {"sessions": {local_id: {"tokens": n, "last": ms}}, "rules": {…}} (no titles or
// content; the rules are in rules.go), and the badge (badge.js) is appended to scripts claude.ai runs as it
// starts (startup.go picks them: by how they import each other, not by name) inside Claude's Chromium disk
// cache. Those assets are immutable, so Chromium serves them from the cache. When Claude's web app starts
// using new ones, `serve` patches them within a minute; they load the next time Claude starts.
// (A reload isn't enough: Chromium keeps the script the open page already ran in memory.)
// On Windows the cache uses Chromium's blockfile format (blockfile.go), which can only change while
// Claude is closed, so there the patch goes in the moment Claude quits.
//
// Chromium "simple cache" entry (<hash>_0), version 5:
//
//	header(24) | key | stream1 = body | EOF1(24) | stream0 = response info pickle | sha256(key)? | EOF0(24)
//	EOF = <u64 magic><u32 flags><u32 crc32 of the stream><u32 stream_size><u32 pad>; flags 1 = crc, 2 = key sha256
//
// The body is stored as received (zstd), so we decode, append, re-encode, and fix crc + content-length.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

//go:embed badge.js
var defaultBadge []byte

const port = 47821

// listenPort: the helper's port. CTX_BADGE_PORT changes it for tests (the badge always asks 47821).
var listenPort = envOr("CTX_BADGE_PORT", strconv.Itoa(port))

var version = "dev" // set by build.sh

var (
	home, _     = os.UserHomeDir()
	stateDir    = envOr("CTX_STATE", filepath.Join(home, ".claude-ctx-badge"))
	backupRoot  = envOr("CTX_BADGE_BACKUP", filepath.Join(stateDir, "cache-backup"))
	offFlag     = filepath.Join(stateDir, "autopatch-off")
	userBadge   = filepath.Join(stateDir, "badge.js")
	projectsDir = filepath.Join(home, ".claude", "projects")
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

// ── 1. Session data ──────────────────────────────────────────────────────────────────────────────────────

// sessionUsage is what a session's transcript says of its context and its prompt cache, at its last reply.
type sessionUsage struct {
	tokens *int  // the context's size
	ttl    int   // how long the prompt cache lasts, in minutes (5 or 60; 0: unknown)
	at     int64 // when the reply came (unix ms; 0: unknown): the prompt cache was used just before
}

type usageEntry struct {
	mtime time.Time
	size  int64
	u     sessionUsage
}

var (
	usageMu    sync.Mutex
	usageCache = map[string]usageEntry{}
)

// lastUsage reads a transcript's last reply (in the main conversation, not a subagent's). Claude Code asks
// for a prompt cache of 5 minutes or an hour: a subscription gets an hour, an API key 5 minutes, unless set
// otherwise. Each reply says which it wrote; one that wrote none (all of it was cached) doesn't say, so the
// latest reply that did tells.
func lastUsage(path string) (u sessionUsage) {
	st, err := os.Stat(path)
	if err != nil {
		return u
	}
	usageMu.Lock()
	hit, ok := usageCache[path]
	usageMu.Unlock()
	if ok && hit.mtime.Equal(st.ModTime()) && hit.size == st.Size() {
		return hit.u
	}
	f, err := os.Open(path)
	if err != nil {
		return u
	}
	defer f.Close()
	off := st.Size() - 2_000_000 // read the tail only
	if off < 0 {
		off = 0
	}
	f.Seek(off, io.SeekStart)
	data, _ := io.ReadAll(f)
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0 && u.ttl == 0; i-- {
		var row struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Timestamp   string `json:"timestamp"`
			Message     struct {
				Usage *struct {
					In    int `json:"input_tokens"`
					Read  int `json:"cache_read_input_tokens"`
					Write int `json:"cache_creation_input_tokens"`
					Out   int `json:"output_tokens"`
					Kinds *struct {
						Hour int `json:"ephemeral_1h_input_tokens"`
						Min5 int `json:"ephemeral_5m_input_tokens"`
					} `json:"cache_creation"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &row) != nil || row.IsSidechain || row.Type != "assistant" || row.Message.Usage == nil {
			continue
		}
		r := row.Message.Usage
		if u.tokens == nil {
			t := r.In + r.Read + r.Write + r.Out
			u.tokens = &t
			if at, err := time.Parse(time.RFC3339Nano, row.Timestamp); err == nil {
				u.at = at.UnixMilli()
			}
		}
		if k := r.Kinds; k == nil { // an older Claude Code: it doesn't say
			break
		} else if k.Hour+k.Min5 > 0 {
			u.ttl = 60
			if k.Min5 > k.Hour {
				u.ttl = 5
			}
		}
	}
	usageMu.Lock()
	usageCache[path] = usageEntry{st.ModTime(), st.Size(), u}
	usageMu.Unlock()
	return u
}

// sessionInfo is what the badge gets for a session.
type sessionInfo struct {
	Tokens *int  `json:"tokens"`          // the context's size
	Last   any   `json:"last"`            // its last activity, as Claude keeps it
	Reply  int64 `json:"reply,omitempty"` // when its last reply came (unix ms)
	TTL    int   `json:"ttl,omitempty"`   // how long its prompt cache lasts, in minutes: 5 or 60
}

func collect() map[string]sessionInfo {
	out := map[string]sessionInfo{}
	var metas []string
	for _, p := range profiles() { // session ids are unique, so every Claude app's sessions share one map
		m, _ := filepath.Glob(filepath.Join(p.sessions(), "*", "*", "local_*.json"))
		metas = append(metas, m...)
	}
	for _, m := range metas {
		raw, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var d struct {
			SessionID    string `json:"sessionId"`
			Cli          string `json:"cliSessionId"`
			LastCli      string `json:"lastAssistantCliSessionId"`
			LastActivity any    `json:"lastActivityAt"`
			IsArchived   bool   `json:"isArchived"`
		}
		if json.Unmarshal(raw, &d) != nil || d.SessionID == "" || d.IsArchived {
			continue
		}
		cli := d.LastCli
		if cli == "" {
			cli = d.Cli
		}
		var u sessionUsage
		if cli != "" {
			if hits, _ := filepath.Glob(filepath.Join(projectsDir, "*", cli+".jsonl")); len(hits) > 0 {
				u = lastUsage(hits[0])
			}
		}
		out[d.SessionID] = sessionInfo{u.tokens, d.LastActivity, u.at, u.ttl}
	}
	return out
}

// lastBadgeHit is when a badge running in Claude last asked for data (unix ns): proof that Claude shows it.
var lastBadgeHit atomic.Int64

func handleSessions(w http.ResponseWriter, r *http.Request) {
	badgeAsked(r)
	sendJSON(w, collect())
}

// badgeAsked notes a request from a badge running in Claude. The badge asks from Claude's page, so its
// requests carry an Origin; `ctx-badge status` and other local checks don't, and don't count.
func badgeAsked(r *http.Request) bool {
	if r.Header.Get("Origin") == "" {
		return false
	}
	if prev := lastBadgeHit.Swap(time.Now().UnixNano()); time.Since(time.Unix(0, prev)) > 150*time.Second {
		logf("Claude is showing the badge")
	}
	return true
}

// sendJSON answers the badge, which asks from Claude's page (https://claude.ai).
func sendJSON(w http.ResponseWriter, v any) {
	body, _ := json.Marshal(v)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cache-Control", "no-store")
	w.Write(body)
}

// ── 2. Cache patch ───────────────────────────────────────────────────────────────────────────────────────

const (
	magicH uint64 = 0xFCFB6D1BA7725C30
	magicE uint64 = 0xF4FA6F45970D41D8
)

var (
	preloadRE = regexp.MustCompile(`rel="modulepreload" href="https://assets-proxy\.anthropic\.com/claude-ai/v2/assets/v1/(index-[\w-]+\.js)"`)
	encRE     = regexp.MustCompile(`(?i)\x00content-encoding:[ \t]*([a-z0-9-]+)`) // "name:value" (HTTP/2, 3) or "name: value"
	clenRE    = regexp.MustCompile(`(?i)(\x00content-length:[ \t]*)\d+`)
	mark      = []byte("/*claude-ctx-badge")
	magicEB   = binary.LittleEndian.AppendUint64(nil, magicE)
)

// currentBadge: the user's own badge code (~/.claude-ctx-badge/badge.js) if there is one, else the built-in.
func currentBadge() ([]byte, string) {
	if b, err := os.ReadFile(userBadge); err == nil && !stockBadge(b) {
		return b, userBadge
	}
	return defaultBadge, "built-in"
}

// stockBadge: an unchanged copy of a built-in badge. "Customize Badge…" in 1.0 wrote one as soon as it was
// clicked, and `ctx-badge edit` does as soon as it runs; using it would keep an old badge for no reason.
func stockBadge(b []byte) bool {
	sum := sha256.Sum256(b)
	return bytes.Equal(b, defaultBadge) || map[string]bool{
		"e4c3ee095cac770c6e7187f27d449d64b0ff14f002d7b2cd7ab323ed26466679": true, // 1.0.0, 1.0.1
		"f64b649e0633fa2f9565c8e91642295bfbc4e63c66c9d029a357588d8e2fd31c": true, // 1.0.2
		"67dbd5f33ddb87cf0a136430cf64a4e3b251768f91f956dcd63e3e4f0f6a3d10": true, // 1.0.3, Windows test build
		"5ceabb82d456fa35afc1a8388b56d4fba09f9bb42c993b0e0551fc9586f4c5e5": true, // 1.1.0
		"6d02bfec7fb24cc6259045498c188a4ab8956632d46d2a99aa850abd2db4dc0e": true, // 1.1.1
		"c6b67cd2bbb45a90c1805b9305546f3a3c33e50507c7fb25d94d2ab7bfb084db": true, // 1.1.2
	}[hex.EncodeToString(sum[:])]
}

// injection is the code appended to a start-up script: the badge, run in Claude's top window by the first
// of the scripts carrying it (startup.go). A script may run before the page has a body (a preload helper
// runs before the app does); the badge then waits for it. In a worker (some carriers are workers' scripts)
// it does nothing. __ctxBadgeStarted says which badge runs; the badge sends it along when it asks for data.
func injection(badge []byte) []byte {
	var src bytes.Buffer
	src.WriteString("try{if(typeof window!=='undefined'&&window.top===window&&!window.__ctxBadgeStarted){" +
		"window.__ctxBadgeStarted='" + badgeID(badge) + "';const run=()=>{try{")
	src.Write(badge)
	src.WriteString("\n}catch(e){console.warn('[ctx-badge]',e)}};" +
		"document.body?run():document.addEventListener('DOMContentLoaded',run,{once:true})}}" +
		"catch(e){console.warn('[ctx-badge]',e)}\n")
	return src.Bytes()
}

func badgeID(badge []byte) string {
	sum := sha256.Sum256(badge)
	return hex.EncodeToString(sum[:])[:12]
}

func badgeTag(badge []byte) []byte {
	sum := sha256.Sum256(injection(badge))
	return []byte(string(mark) + ":" + hex.EncodeToString(sum[:])[:12] + "*/")
}

// withBadge returns the script with the badge appended (in place of an older one). fresh: the script had
// no badge, so it is Claude's original.
func withBadge(js, badge []byte) (out []byte, changed, fresh bool) {
	tag := badgeTag(badge)
	if bytes.Contains(js, tag) {
		return js, false, false
	}
	js, had := withoutBadge(js)
	var src bytes.Buffer
	src.Write(js)
	src.WriteString("\n")
	src.Write(tag)
	src.WriteString("\n")
	src.Write(injection(badge))
	return src.Bytes(), true, !had
}

func withoutBadge(js []byte) ([]byte, bool) {
	if i := bytes.Index(js, append([]byte("\n"), mark...)); i >= 0 {
		return js[:i], true
	}
	return js, false
}

// cacheEntry is one entry of Claude's HTTP cache. In the simple cache (macOS, Linux) each entry is a file;
// in the blockfile cache (Windows, see blockfile.go) entries share a few files and are found by key.
type cacheEntry struct {
	dir, key string
	path     string // simple cache: the entry's file
}

func (ce cacheEntry) name() string { return baseName(ce.key) }

func (ce cacheEntry) read() (*entry, error) {
	if ce.path == "" {
		return bfRead(ce)
	}
	return readEntry(ce.path)
}

type layout struct{ bodyStart, eof1, s0Start, size0, eof0 int }

func split(b []byte) (layout, error) {
	var L layout
	if len(b) < 48 {
		return L, errors.New("entry too small")
	}
	L.bodyStart = 24 + int(binary.LittleEndian.Uint32(b[12:]))
	i := bytes.Index(b[L.bodyStart:], magicEB) // first EOF ends stream 1 (the body)
	if i < 0 {
		return L, errors.New("incomplete entry")
	}
	L.eof1 = L.bodyStart + i
	L.eof0 = len(b) - 24 // last EOF ends stream 0
	if !bytes.Equal(b[L.eof0:L.eof0+8], magicEB) {
		return L, errors.New("unexpected entry layout")
	}
	flags0 := binary.LittleEndian.Uint32(b[L.eof0+8:])
	L.size0 = int(binary.LittleEndian.Uint32(b[L.eof0+16:]))
	L.s0Start = L.eof1 + 24
	sha := 0
	if flags0&2 != 0 {
		sha = 32
	}
	if L.s0Start+L.size0+sha != L.eof0 {
		return L, errors.New("stream 0 size mismatch")
	}
	return L, nil
}

type entry struct {
	b        []byte // simple cache: the whole file
	L        layout
	body, s0 []byte
	enc      string
}

func readEntry(path string) (*entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	L, err := split(b)
	if err != nil {
		return nil, err
	}
	e := &entry{b: b, L: L, body: b[L.bodyStart:L.eof1], s0: b[L.s0Start : L.s0Start+L.size0]}
	e.enc = encodingOf(e.s0)
	return e, nil
}

// encodingOf reads content-encoding from the response info.
func encodingOf(s0 []byte) string {
	if m := encRE.FindSubmatch(s0); m != nil {
		return strings.ToLower(string(m[1]))
	}
	return ""
}

var (
	zdec, _ = zstd.NewReader(nil)
	zenc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithWindowSize(1<<20))
)

func decode(body []byte, enc string) ([]byte, error) {
	switch enc {
	case "zstd":
		return zdec.DecodeAll(body, nil)
	case "gzip":
		r, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	case "", "identity", "dcz", "dcb":
		// Compression-dictionary responses (dcz, dcb) are decoded before they reach the cache, which keeps
		// the header but the plain body, and Chromium doesn't decode them again when it reads them back.
		return body, nil
	}
	return nil, fmt.Errorf("%s-encoded entry not supported", enc)
}

func encode(js []byte, enc string) []byte {
	switch enc {
	case "zstd":
		return zenc.EncodeAll(js, nil)
	case "gzip":
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Write(js)
		w.Close()
		return buf.Bytes()
	}
	return js
}

// fixHeaders rewrites content-length inside the HttpResponseInfo pickle (raw headers are a pickled string).
func fixHeaders(s0 []byte, newLen int) ([]byte, error) {
	h := bytes.Index(s0, []byte("HTTP/"))
	if h < 4 {
		return nil, errors.New("no response headers")
	}
	slen := int(int32(binary.LittleEndian.Uint32(s0[h-4:])))
	if h+slen > len(s0) {
		return nil, errors.New("bad header length")
	}
	raw := s0[h : h+slen]
	newRaw := clenRE.ReplaceAll(raw, []byte("${1}"+strconv.Itoa(newLen)))
	padOld, padNew := (4-slen%4)%4, (4-len(newRaw)%4)%4
	out := append([]byte{}, s0[:h-4]...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(newRaw)))
	out = append(out, newRaw...)
	out = append(out, make([]byte, padNew)...)
	out = append(out, s0[h+slen+padOld:]...)
	binary.LittleEndian.PutUint32(out, uint32(len(out)-4)) // pickle header: payload size
	return out, nil
}

var (
	// Builds of claude.ai before December 2026 left their page in the cache, and it named their entry script
	// (index-*.js, in this folder) in a <link rel=modulepreload>.
	assetBase = "https://assets-proxy.anthropic.com/claude-ai/v2/assets/v1/"
	pageURLs  = []string{"https://claude.ai/epitaxy?coldLaunch=1", "https://claude.ai/epitaxy", "https://claude.ai/"}
	pageSite  = "https://claude.ai"
)

// cacheKeys are the keys Chromium may store url under: "1/0/" + url (Claude's Electron doesn't split the
// cache by site), or the split-cache form for a page of claude.ai.
func cacheKeys(url string) []string {
	return []string{"1/0/" + url, "1/0/_dk_" + pageSite + " " + pageSite + " " + url}
}

// Chromium names each simple-cache file after its key: the first 8 bytes of SHA-1(key), little-endian, in
// hex. So the few entries we need are opened directly instead of scanning the cache (often 100k+ files).
func entryPath(cacheDir, key string) string { return entryFile(cacheDir, keyHash(key)) }

func keyHash(key string) uint64 {
	sum := sha1.Sum([]byte(key))
	return binary.LittleEndian.Uint64(sum[:8])
}

func entryFile(cacheDir string, hash uint64) string {
	return filepath.Join(cacheDir, fmt.Sprintf("%016x_0", hash))
}

// lookup finds url's cache entry, if any, under either key it may have.
func lookup(cacheDir, url string) (cacheEntry, bool) {
	for _, key := range cacheKeys(url) {
		if ce, ok := lookupKey(cacheDir, key); ok {
			return ce, true
		}
	}
	return cacheEntry{}, false
}

// lookupKey finds the cache entry stored under key, if any (the stored key is compared, so a hash collision
// can't match).
func lookupKey(cacheDir, key string) (cacheEntry, bool) {
	if isBlockfile(cacheDir) {
		return bfLookupKey(cacheDir, key)
	}
	p := entryPath(cacheDir, key)
	f, err := os.Open(p)
	if err != nil {
		return cacheEntry{}, false
	}
	head := make([]byte, 24+len(key))
	n, _ := io.ReadFull(f, head)
	f.Close()
	if n == len(head) && binary.LittleEndian.Uint64(head) == magicH &&
		int(binary.LittleEndian.Uint32(head[12:])) == len(key) && string(head[24:]) == key {
		return cacheEntry{dir: cacheDir, key: key, path: p}, true
	}
	return cacheEntry{}, false
}

func pageNames(cacheDir string) map[string]bool {
	names := map[string]bool{}
	for _, u := range pageURLs {
		ce, ok := lookup(cacheDir, u)
		if !ok {
			continue
		}
		e, err := ce.read()
		if err != nil {
			continue
		}
		if html, err := decode(e.body, e.enc); err == nil {
			for _, m := range preloadRE.FindAllSubmatch(html, -1) {
				names[string(m[1])] = true
			}
		}
	}
	return names
}

// startupEntries: the cached scripts claude.ai runs as it starts, which get the badge (startup.go).
func startupEntries(cacheDir string) []cacheEntry {
	var out []cacheEntry
	add := func(ce cacheEntry, ok bool) {
		if ok && !slices.ContainsFunc(out, func(o cacheEntry) bool { return o.key == ce.key }) {
			out = append(out, ce)
		}
	}
	for name := range pageNames(cacheDir) {
		add(lookup(cacheDir, assetBase+name))
	}
	for _, key := range startScripts(cacheDir) {
		add(lookupKey(cacheDir, key))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name() < out[j].name() })
	return out
}

func baseName(key string) string { return key[strings.LastIndex(key, "/")+1:] }

// patchSimple appends the badge to a simple-cache entry. Returns true if it changed the file.
func patchSimple(path string, badge []byte, backupDir string) (bool, error) {
	e, err := readEntry(path)
	if err != nil {
		return false, err
	}
	js, err := decode(e.body, e.enc)
	if err != nil {
		return false, err
	}
	js, changed, fresh := withBadge(js, badge)
	if !changed {
		return false, nil
	}
	if fresh {
		if err := copyFile(path, filepath.Join(backupDir, filepath.Base(path)), 0o600); err != nil {
			return false, fmt.Errorf("backup: %w", err)
		}
	}
	newBody := encode(js, e.enc)
	newS0, err := fixHeaders(e.s0, len(newBody))
	if err != nil {
		return false, err
	}
	L, b := e.L, e.b
	sha := b[L.s0Start+L.size0 : L.eof0]
	eof := func(flags uint32, data []byte, size int) []byte {
		o := binary.LittleEndian.AppendUint64(nil, magicE)
		o = binary.LittleEndian.AppendUint32(o, flags)
		o = binary.LittleEndian.AppendUint32(o, crc32.ChecksumIEEE(data))
		o = binary.LittleEndian.AppendUint32(o, uint32(size))
		return binary.LittleEndian.AppendUint32(o, 0)
	}
	var out bytes.Buffer
	out.Write(b[:L.bodyStart])
	out.Write(newBody)
	out.Write(eof(binary.LittleEndian.Uint32(b[L.eof1+8:]), newBody, 0))
	out.Write(newS0)
	out.Write(sha)
	out.Write(eof(binary.LittleEndian.Uint32(b[L.eof0+8:]), newS0, len(newS0)))
	return true, replaceEntry(path, out.Bytes())
}

// patchAll patches every Claude app's start-up scripts lacking the current badge (simple-cache files written
// < minAge ago wait for a later round), and keeps it current in scripts patched before that Claude still
// uses; older ones get their original back. waiting: a blockfile cache needs the badge but its Claude is open.
func patchAll(minAge time.Duration) (done []string, waiting bool) {
	badge, _ := currentBadge()
	for _, p := range profiles() {
		entries := startupEntries(p.cache())
		if isBlockfile(p.cache()) {
			d, w := bfPatchProfile(p, entries, badge)
			done, waiting = append(done, d...), waiting || w
			continue
		}
		keep, old := patchedBefore(p, entries)
		for _, b := range old {
			putBack(p.cache(), b)
		}
		for _, ce := range append(entries, keep...) {
			if st, err := os.Stat(ce.path); err != nil || time.Since(st.ModTime()) < minAge {
				continue
			}
			changed, err := patchSimple(ce.path, badge, p.backup())
			if err != nil {
				logf("can't patch %s/%s: %v", p.Name, ce.name(), err)
			} else if changed {
				done = append(done, p.Name+": "+ce.name())
			}
		}
	}
	return done, waiting
}

// restoreAll puts every backed-up original back (for the Claude folders that still exist) and drops the
// backups. waiting: a blockfile cache has originals to put back, but its Claude is open.
func restoreAll() (n int, waiting bool) {
	for _, p := range profiles() {
		if isBlockfile(p.cache()) {
			k, w := bfRestoreProfile(p)
			n, waiting = n+k, waiting || w
			continue
		}
		backups, _ := filepath.Glob(filepath.Join(p.backup(), "*_0"))
		for _, f := range backups {
			if dst := filepath.Join(p.cache(), filepath.Base(f)); fileExists(dst) && restoreEntry(f, dst) == nil {
				n++
			}
			os.Remove(f)
		}
	}
	return n, waiting
}

type claudeInfo struct {
	ready   int  // Claude apps with a cached start-up script
	running bool // one of them is open
	pending bool // a start-up script lacks the current badge
	waiting bool // ...and can only get it once its Claude quits (a blockfile cache, on Windows)
}

// claudeState sums up the Claude apps.
func claudeState() (st claudeInfo) {
	badge, _ := currentBadge()
	tag := badgeTag(badge)
	for _, p := range profiles() {
		open := p.Running || profileLocked(p.Dir)
		st.running = st.running || open
		entries := startupEntries(p.cache())
		if len(entries) == 0 {
			continue
		}
		st.ready++
		for _, ce := range entries {
			if e, err := ce.read(); err == nil {
				if js, err := decode(e.body, e.enc); err == nil && !bytes.Contains(js, tag) {
					st.pending = true
					st.waiting = st.waiting || open && isBlockfile(p.cache())
				}
			}
		}
	}
	return st
}

// waitForQuit returns once a Claude with a blockfile cache to change has quit (its lock is gone), or after d.
func waitForQuit(d time.Duration) {
	var open []string
	for _, p := range profiles() {
		if isBlockfile(p.cache()) && profileLocked(p.Dir) {
			open = append(open, p.Dir)
		}
	}
	if len(open) == 0 { // quitting: its last processes still hold the cache
		time.Sleep(time.Second)
		return
	}
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(500 * time.Millisecond)
		for _, dir := range open {
			if !profileLocked(dir) {
				return
			}
		}
	}
}

func watch() {
	for {
		var waiting bool
		if _, err := os.Stat(offFlag); err != nil {
			var done []string
			done, waiting = patchAll(15 * time.Second)
			for _, name := range done {
				logf("patched %s — %s to load the badge", name, reopenHint)
			}
		} else {
			_, waiting = restoreAll() // paused: a blockfile cache is restored once its Claude quits
		}
		if waiting {
			waitForQuit(10 * time.Second)
			continue
		}
		if !findScripts() {
			time.Sleep(10 * time.Second)
		}
	}
}

// ── 3. Install ───────────────────────────────────────────────────────────────────────────────────────────

func copyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeAtomic(dst, b, mode)
}

// replaceEntry writes a simple-cache entry in place of the one at path (through a new file in the cache
// folder), then gives the folder back its time. Chromium keeps the folder's time in its index of the cache;
// finding the folder changed since, it doesn't trust the index and rebuilds it from the files, taking each
// entry's last use from when its file was last read, by anything: Claude would forget which scripts it
// really ran last. Replacing an entry doesn't change what the index holds.
func replaceEntry(path string, b []byte) error {
	dir := filepath.Dir(path)
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if err := writeAtomic(path, b, 0o600); err != nil {
		return err
	}
	os.Chtimes(dir, time.Time{}, st.ModTime()) // a zero time leaves the folder's access time as is
	return nil
}

// restoreEntry puts a simple-cache entry's backup back in its place (replaceEntry).
func restoreEntry(backup, dst string) error {
	b, err := os.ReadFile(backup)
	if err != nil {
		return err
	}
	return replaceEntry(dst, b)
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".ctxtmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func helperUp() bool {
	c := http.Client{Timeout: time.Second}
	r, err := c.Get("http://127.0.0.1:" + listenPort + "/sessions")
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == 200
}

func ok(format string, a ...any)   { fmt.Printf("\033[1;32m✓\033[0m "+format+"\n", a...) }
func warn(format string, a ...any) { fmt.Printf("\033[1;33m!\033[0m "+format+"\n", a...) }

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func status() {
	badge, src := currentBadge()
	tag := badgeTag(badge)
	backups := 0
	for _, p := range profiles() {
		run := ""
		if p.Running {
			run = " (running)"
		}
		fmt.Printf("%s%s  %s\n", p.Name, run, p.Dir)
		bf := isBlockfile(p.cache())
		if bf {
			fmt.Println("  blockfile cache: changes are made while this Claude is closed")
		}
		entries := startupEntries(p.cache())
		if len(entries) == 0 {
			fmt.Println("  start-up script not cached yet")
		}
		for _, ce := range entries {
			state := "original"
			if e, err := ce.read(); err != nil {
				state = "unreadable (" + err.Error() + ")"
			} else if js, err := decode(e.body, e.enc); err != nil {
				state = "unreadable (" + err.Error() + ")"
			} else if bytes.Contains(js, tag) {
				state = "current badge"
			} else if bytes.Contains(js, mark) {
				state = "older badge"
			}
			fmt.Printf("  %s: %s\n", ce.name(), state)
		}
		b, _ := filepath.Glob(filepath.Join(p.backup(), "*_0"))
		backups += len(b) + len(bfBackups(p.backup()))
	}
	auto := "on"
	if fileExists(offFlag) {
		auto = "off"
	}
	helper := "not running"
	if helperUp() {
		helper = "running"
	}
	fmt.Printf("badge: %s | auto-patching: %s | helper: %s | backups: %d\n", src, auto, helper, backups)
	rules, from := loadRules(), "defaults"
	if rules != defaultRules {
		from = rulesFile
	}
	step := func(i int) string {
		return strconv.FormatFloat(float64(rules.Tokens[i])/1000, 'f', -1, 64) + "k / " + strconv.Itoa(rules.Minutes[i]) + " min"
	}
	fmt.Printf("color rules (%s): blue under %s, yellow under %s, orange under %s, then red\n", from, step(0), step(1), step(2))
}

func edit() error {
	if !fileExists(userBadge) {
		if err := writeAtomic(userBadge, defaultBadge, 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("Editing %s — save it, wait ~10 s, then %s.\nDelete the file to go back to the built-in badge.\n"+
		"(Only the built-in badge follows Color Rules, in the app's menu.)\n", userBadge, reopenHint)
	return openText(userBadge)
}

func main() {
	cmd := "help"
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-psn") {
		cmd = os.Args[1]
	} else if appModeDefault() {
		cmd = "app" // opened from Finder / the desktop: run in the menu bar or tray
	}
	if cmd != "app" {
		attachConsole()
	}
	os.MkdirAll(stateDir, 0o755)
	var err error
	switch cmd {
	case "serve":
		go watch()
		logf("serving 127.0.0.1:%s; Color Rules: %s", listenPort, colorRulesURL())
		mux := http.NewServeMux()
		routes(mux)
		err = http.ListenAndServe("127.0.0.1:"+listenPort, mux)
	case "app":
		runMenuBar()
	case "install":
		err = install()
	case "uninstall":
		uninstall()
	case "patch":
		os.Remove(offFlag)
		findScripts()
		if claudeState().ready == 0 {
			err = errors.New("couldn't find Claude's start-up script in the cache; open Claude once and retry")
			break
		}
		done, waiting := patchAll(0)
		switch {
		case len(done) > 0:
			fmt.Println("patched", strings.Join(done, ", "))
			fmt.Println("If Claude is open, " + reopenHint + " to load it.")
		case waiting:
			fmt.Println("Claude is open, and its cache can only change while it's closed: quit Claude and run this again.")
			fmt.Println("(The Context Badge app does this by itself as soon as Claude quits.)")
		default:
			fmt.Println("already patched")
		}
	case "restore":
		os.WriteFile(offFlag, nil, 0o644)
		n, waiting := restoreAll()
		fmt.Printf("restored %d file(s); auto-patching is off until you run `patch`. %s to remove the badges.\n", n, reopenHint)
		if waiting {
			fmt.Println("Claude is open, and its cache can only change while it's closed: quit Claude and run this again.")
		}
	case "status":
		status()
	case "version":
		fmt.Println(version)
	case "edit":
		err = edit()
	default:
		fmt.Println(usage)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "\033[1;31m✗\033[0m %v\n", err)
		os.Exit(1)
	}
}

const usage = `ctx-badge — context size + idle time on every Claude desktop sidebar session

  Open the Context Badge app for the menu bar / tray version. Command line:

  ctx-badge install     install for this user (starts at login) and add the badge
  ctx-badge uninstall   put Claude's original file back and remove everything
  ctx-badge status      show what is patched
  ctx-badge version     print the version
  ctx-badge edit        change the badge's code (for colors, use Color Rules in the app's menu)
  ctx-badge patch       patch Claude now (turns auto-patching back on)
  ctx-badge restore     put Claude's original file back and pause auto-patching
  ctx-badge serve       run the helper in the foreground (the login agent does this)`
