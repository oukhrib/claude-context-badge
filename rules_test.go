package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRulesCheck(t *testing.T) {
	if err := defaultRules.check(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []colorRules{
		{Tokens: [3]int{50_000, 50_000, 300_000}, Minutes: [3]int{15, 30, 45}},     // not increasing
		{Tokens: [3]int{500, 100_000, 300_000}, Minutes: [3]int{15, 30, 45}},       // under 1k
		{Tokens: [3]int{50_000, 100_000, 300_000}, Minutes: [3]int{15, 30, 61}},    // over an hour
		{Tokens: [3]int{50_000, 100_000, 300_000}, Minutes: [3]int{0, 30, 45}},     // zero
		{Tokens: [3]int{50_000, 100_000, 300_000}, Minutes: [3]int{30, 15, 45}},    // not increasing
		{Tokens: [3]int{50_000, 100_000, 20_000_000}, Minutes: [3]int{15, 30, 45}}, // over 10M
	} {
		if r.check() == nil {
			t.Errorf("%+v passed", r)
		}
	}
	if err := (colorRules{Tokens: [3]int{1_000, 2_000, 10_000_000}, Minutes: [3]int{1, 2, 60}}).check(); err != nil {
		t.Errorf("edges: %v", err)
	}
}

// useTempState points the files the helper keeps at a test folder, and finds no Claude.
func useTempState(t *testing.T) string {
	dir := t.TempDir()
	oldState, oldRules, oldBadge, oldKnown, oldBackup := stateDir, rulesFile, userBadge, knownFile, backupRoot
	stateDir, rulesFile, userBadge = dir, filepath.Join(dir, "color-rules.json"), filepath.Join(dir, "badge.js")
	knownFile, backupRoot = filepath.Join(dir, "start-scripts.json"), filepath.Join(dir, "cache-backup")
	t.Cleanup(func() {
		stateDir, rulesFile, userBadge, knownFile, backupRoot = oldState, oldRules, oldBadge, oldKnown, oldBackup
	})
	t.Setenv("CTX_BADGE_PROFILES", filepath.Join(dir, "no-claude"))
	return dir
}

func TestSaveAndLoadRules(t *testing.T) {
	useTempState(t)
	if loadRules() != defaultRules {
		t.Fatal("no file: want the defaults")
	}
	mine := colorRules{Tokens: [3]int{80_000, 150_000, 400_000}, Minutes: [3]int{10, 20, 55}}
	if err := saveRules(mine); err != nil {
		t.Fatal(err)
	}
	if got := loadRules(); got != mine {
		t.Fatalf("loaded %+v", got)
	}
	if saveRules(colorRules{}) == nil || loadRules() != mine {
		t.Fatal("bad rules were saved")
	}
	if err := saveRules(defaultRules); err != nil || fileExists(rulesFile) {
		t.Fatalf("saving the defaults should remove the file (%v)", err)
	}
	os.WriteFile(rulesFile, []byte(`{"tokens":[3,2,1],"minutes":[1,2,3]}`), 0o644)
	if loadRules() != defaultRules {
		t.Fatal("a file that makes no sense: want the defaults")
	}
}

// Before 1.2 a saved file kept the default idle times of then, even when only the sizes were changed.
func TestOldIdleDefaultsFollowTheNewOnes(t *testing.T) {
	useTempState(t)
	os.WriteFile(rulesFile, []byte(`{"tokens":[50000,100000,400000],"minutes":[15,45,60]}`), 0o644)
	want := colorRules{Tokens: [3]int{50_000, 100_000, 400_000}, Minutes: defaultRules.Minutes}
	if got := loadRules(); got != want {
		t.Fatalf("got %+v", got)
	}
	os.WriteFile(rulesFile, []byte(`{"tokens":[50000,100000,400000],"minutes":[10,45,60]}`), 0o644)
	if got := loadRules(); got.Minutes != [3]int{10, 45, 60} {
		t.Fatalf("changed idle times were replaced: %+v", got)
	}
	chosen := colorRules{Tokens: [3]int{50_000, 100_000, 400_000}, Minutes: oldMinutes} // picked in 1.2 or later
	if err := saveRules(chosen); err != nil || loadRules() != chosen {
		t.Fatalf("saved %+v, loaded %+v (%v)", chosen, loadRules(), err)
	}
}

func TestStockBadges(t *testing.T) {
	dir := useTempState(t)
	if !stockBadge(defaultBadge) || stockBadge([]byte("// mine")) {
		t.Fatal("stockBadge")
	}
	os.WriteFile(filepath.Join(dir, "badge.js"), defaultBadge, 0o644)
	if customBadge() != "" {
		t.Fatal("an unchanged copy counts as customized")
	}
	os.WriteFile(filepath.Join(dir, "badge.js"), []byte("// mine"), 0o644)
	if customBadge() == "" {
		t.Fatal("a changed copy isn't used")
	}
}

func request(method, target, host string, header map[string]string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = host
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	routes(mux)
	mux.ServeHTTP(w, r)
	return w
}

func TestRulesPage(t *testing.T) {
	useTempState(t)
	const host = "127.0.0.1:47821"
	if w := request("GET", "/rules", host, nil, ""); w.Code != 403 {
		t.Errorf("no key: %d", w.Code)
	}
	if w := request("GET", "/rules?key="+rulesKey, "evil.example:47821", nil, ""); w.Code != 403 {
		t.Errorf("another host name: %d", w.Code)
	}
	w := request("GET", "/rules?key="+rulesKey, host, nil, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"key":"`+rulesKey+`"`) ||
		!strings.Contains(w.Body.String(), `"rules":{"tokens":[50000,100000,250000],"minutes":[15,30,45]}`) ||
		strings.Contains(w.Body.String(), "/*DATA*/") || w.Header().Get("Access-Control-Allow-Origin") != "" ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("page: %d %v", w.Code, w.Header())
	}

	key := map[string]string{"X-Ctx-Key": rulesKey, "Content-Type": "application/json"}
	mine := `{"tokens":[80000,150000,400000],"minutes":[10,20,55]}`
	if w := request("POST", "/rules", host, map[string]string{"Content-Type": "application/json"}, mine); w.Code != 403 {
		t.Errorf("no key: %d", w.Code)
	}
	evil := map[string]string{"X-Ctx-Key": rulesKey, "Origin": "https://evil.example"}
	if w := request("POST", "/rules", host, evil, mine); w.Code != 403 || fileExists(rulesFile) {
		t.Errorf("another site: %d", w.Code)
	}
	if w := request("POST", "/rules", host, key, `{"tokens":[80000,70000,400000],"minutes":[10,20,55]}`); w.Code != 400 ||
		!strings.Contains(w.Body.String(), "bigger than the one above") {
		t.Errorf("bad rules: %d %s", w.Code, w.Body)
	}
	same := map[string]string{"X-Ctx-Key": rulesKey, "Origin": "http://" + host}
	w = request("POST", "/rules", host, same, mine)
	var out struct{ Message, Error string }
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || out.Error != "" || !strings.HasPrefix(out.Message, "Saved.") {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if got := loadRules(); got.Minutes != [3]int{10, 20, 55} {
		t.Fatalf("saved %+v", got)
	}

	// The badge gets the sessions and the rules; anyone may read them (Claude's page asks from claude.ai).
	w = request("GET", "/badge", host, nil, "")
	var b struct {
		Sessions map[string]any
		Rules    colorRules
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || b.Sessions == nil || b.Rules.Tokens != [3]int{80_000, 150_000, 400_000} ||
		w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("badge: %s %v", w.Body, err)
	}
	if w := request("GET", "/sessions", host, nil, ""); w.Code != 200 || !strings.HasPrefix(w.Body.String(), "{") {
		t.Fatalf("sessions: %d", w.Code)
	}
}

func TestUseBuiltinBadge(t *testing.T) {
	dir := useTempState(t)
	os.WriteFile(filepath.Join(dir, "badge.js"), []byte("// mine"), 0o644)
	key := map[string]string{"X-Ctx-Key": rulesKey}
	if w := request("POST", "/rules/builtin", "127.0.0.1:47821", nil, "{}"); w.Code != 403 || customBadge() == "" {
		t.Fatalf("no key: %d", w.Code)
	}
	if w := request("POST", "/rules/builtin", "127.0.0.1:47821", key, "{}"); w.Code != 200 || customBadge() != "" {
		t.Fatalf("builtin: %d %s", w.Code, w.Body)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "badge-yours-*.js"))
	if len(kept) != 1 {
		t.Fatalf("kept %v", kept)
	}
	if b, _ := os.ReadFile(kept[0]); string(b) != "// mine" {
		t.Fatalf("kept %q", b)
	}
}
