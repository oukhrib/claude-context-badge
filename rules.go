package main

// Color rules: where each badge color starts, for context size and for idle time. A badge takes the lower
// of its two colors (blue, yellow, orange, red), so a big session only turns red once it has also sat idle.
// Once its prompt cache has expired, the badge shows a timer and the idle time instead, whatever the rules.
// The badge gets the rules along with its data (GET /badge), so a change shows without restarting Claude.
// The Color Rules window (menu → Color Rules…) is a page this helper serves (GET /rules).

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed rules.html
var rulesPage string

// colorRules: blue below Tokens[0] (and Minutes[0] idle), yellow below [1], orange below [2], then red.
type colorRules struct {
	Tokens  [3]int `json:"tokens"`
	Minutes [3]int `json:"minutes"`
}

var (
	defaultRules = colorRules{Tokens: [3]int{50_000, 100_000, 250_000}, Minutes: [3]int{15, 30, 45}}
	rulesFile    = filepath.Join(stateDir, "color-rules.json")

	// rulesKey is part of the window's address. Other web pages can't know it, so they can't use the page.
	rulesKey = newKey()
	// lastRulesHit: when a badge that reads the rules (1.1 and later) last asked for data (unix ns).
	lastRulesHit atomic.Int64
	// lastRulesPage: when the Color Rules window last loaded or saved (unix ns).
	lastRulesPage atomic.Int64
	// lastOldBadge: when a badge other than the current built-in one last asked for data (unix ns).
	lastOldBadge atomic.Int64
)

func newKey() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (r colorRules) check() error {
	for i, t := range r.Tokens {
		if t < 1_000 || t > 10_000_000 {
			return errors.New("context sizes go from 1k to 10000k")
		}
		if i > 0 && t <= r.Tokens[i-1] {
			return errors.New("each context size has to be bigger than the one above it")
		}
	}
	for i, m := range r.Minutes {
		if m < 1 || m > 60 {
			return errors.New("idle times go from 1 to 60 minutes")
		}
		if i > 0 && m <= r.Minutes[i-1] {
			return errors.New("each idle time has to be longer than the one above it")
		}
	}
	return nil
}

// loadRules returns the saved rules, or the defaults when none are saved (or the file makes no sense).
func loadRules() colorRules {
	b, err := os.ReadFile(rulesFile)
	if err != nil {
		return defaultRules
	}
	var f savedRules
	if json.Unmarshal(b, &f) != nil {
		return defaultRules
	}
	if f.Version < 2 && f.Minutes == oldMinutes {
		f.Minutes = defaultRules.Minutes
	}
	if f.check() != nil {
		return defaultRules
	}
	return f.colorRules
}

// savedRules is the rules' file. Before 1.2 (no version) it held the default idle times of then even when
// only the sizes had been changed, so those follow the new defaults.
type savedRules struct {
	Version int `json:"version"`
	colorRules
}

var oldMinutes = [3]int{15, 45, 60}

// saveRules saves the rules. Saving the defaults removes the file, so they follow any later defaults.
func saveRules(r colorRules) error {
	if err := r.check(); err != nil {
		return err
	}
	if r == defaultRules {
		if err := os.Remove(rulesFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, _ := json.MarshalIndent(savedRules{2, r}, "", "  ")
	return writeAtomic(rulesFile, append(b, '\n'), 0o644)
}

func routes(mux *http.ServeMux) {
	mux.HandleFunc("/sessions", handleSessions) // what badges before 1.1 ask for
	mux.HandleFunc("/badge", handleBadge)
	mux.HandleFunc("/rules", handleRules)
	mux.HandleFunc("/rules/builtin", handleBuiltinBadge)
}

// handleBadge: the sessions and the color rules, for the badge in Claude.
func handleBadge(w http.ResponseWriter, r *http.Request) {
	if badgeAsked(r) {
		lastRulesHit.Store(time.Now().UnixNano())
		if customBadge() == "" && r.URL.Query().Get("v") != badgeID(defaultBadge) {
			lastOldBadge.Store(time.Now().UnixNano())
		}
	}
	sendJSON(w, struct {
		Sessions map[string]sessionInfo `json:"sessions"`
		Rules    colorRules             `json:"rules"`
	}{collect(), loadRules()})
}

// fromRulesWindow: a request from the Color Rules page itself. It was sent to 127.0.0.1 or localhost (not
// to a web site's name pointed at this computer), by no other page, and with the window's key.
func fromRulesWindow(r *http.Request, key string) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(rulesKey)) == 1
}

const staleWindow = "This window is out of date: open Color Rules again from the Context Badge menu."

func handleRules(w http.ResponseWriter, r *http.Request) {
	lastRulesPage.Store(time.Now().UnixNano())
	switch r.Method {
	case http.MethodGet:
		if !fromRulesWindow(r, r.URL.Query().Get("key")) {
			http.Error(w, "Open Color Rules from the Context Badge menu.", http.StatusForbidden)
			return
		}
		data, _ := json.Marshal(map[string]any{ // json.Marshal escapes <, > and &, so this is safe in <script>
			"rules": loadRules(), "defaults": defaultRules, "key": rulesKey, "custom": customBadge() != "",
		})
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; "+
			"img-src data:; connect-src 'self'; frame-ancestors 'none'")
		io.WriteString(w, strings.Replace(rulesPage, "/*DATA*/null", string(data), 1))
	case http.MethodPost:
		if !fromRulesWindow(r, r.Header.Get("X-Ctx-Key")) {
			pageReply(w, http.StatusForbidden, "", staleWindow)
			return
		}
		var rules colorRules
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rules); err != nil {
			pageReply(w, http.StatusBadRequest, "", "Couldn't read the rules.")
			return
		}
		if err := saveRules(rules); err != nil {
			pageReply(w, http.StatusBadRequest, "", capitalize(err.Error())+".")
			return
		}
		logf("color rules: size %v, idle %v min", rules.Tokens, rules.Minutes)
		pageReply(w, http.StatusOK, rulesSavedMessage(), "")
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func rulesSavedMessage() string {
	switch {
	case time.Since(time.Unix(0, lastRulesHit.Load())) < 150*time.Second:
		return "Saved. Claude's badges change within 30 seconds, or as soon as you click in Claude."
	case customBadge() != "":
		return "Saved. They apply once you use the built-in badge."
	case claudeState().running:
		return "Saved. To see them, " + reopenHint + " once: it still runs the previous badge."
	default:
		return "Saved. Claude uses them the next time you open it."
	}
}

// handleBuiltinBadge sets the user's own badge code aside (renamed, not deleted), so that the built-in
// badge, which reads the rules, takes over.
func handleBuiltinBadge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !fromRulesWindow(r, r.Header.Get("X-Ctx-Key")) {
		pageReply(w, http.StatusForbidden, "", staleWindow)
		return
	}
	if customBadge() == "" {
		pageReply(w, http.StatusOK, "You're using the built-in badge.", "")
		return
	}
	keep := filepath.Join(stateDir, "badge-yours-"+time.Now().Format("2006-01-02-150405")+".js")
	if err := os.Rename(userBadge, keep); err != nil {
		pageReply(w, http.StatusInternalServerError, "", "Couldn't set your badge.js aside: "+err.Error())
		return
	}
	logf("set your badge.js aside as %s", keep)
	pageReply(w, http.StatusOK, fmt.Sprintf("Done. Your badge.js is kept as %s in the same folder. "+
		"To load the built-in badge, %s.", filepath.Base(keep), reopenHint), "")
}

// customBadge: the user's own badge code, when Claude gets that instead of the built-in badge; else "".
func customBadge() string {
	if _, src := currentBadge(); src != "built-in" {
		return src
	}
	return ""
}

func pageReply(w http.ResponseWriter, code int, message, errText string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"message": message, "error": errText})
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// colorRulesURL: the Color Rules page, as the menu opens it.
func colorRulesURL() string {
	return fmt.Sprintf("http://127.0.0.1:%s/rules?key=%s", listenPort, rulesKey)
}
