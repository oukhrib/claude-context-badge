package main

// Linux specifics: Claude's data lives in ~/.config/Claude* (the official desktop app, beta since 2026),
// running instances are found through /proc, and "start at login" is an XDG autostart entry.

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	reopenHint    = "quit Claude and open it again"
	quitKey       = ""
	uninstallText = "This puts Claude's original file back and removes Context Badge, its settings and its autostart entry. Quit and reopen Claude afterwards."
)

var (
	//go:embed assets/icon-256.png
	appIconPNG []byte
	//go:embed assets/tray.png
	trayIcon []byte
	//go:embed assets/tray-paused.png
	trayIconPaused []byte
)

// trayAvailable: a desktop session with D-Bus (not, say, an SSH login), so a tray icon can show.
func trayAvailable() bool { return os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" }

func xdg(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return filepath.Join(home, def)
}

func dataRoot() string { return xdg("XDG_CONFIG_HOME", ".config") }

var (
	installedBin  = filepath.Join(stateDir, "ctx-badge")
	autostartFile = filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "autostart", "context-badge.desktop")
	appEntryFile  = filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "applications", "context-badge.desktop")
	iconFile      = filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "icons", "hicolor", "256x256", "apps", "context-badge.png")
)

// runningDataDirs reads every process's exact argument list from /proc and keeps the Claude ones
// that were started with --user-data-dir (Electron passes it to all its helper processes).
func runningDataDirs() []string {
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	seen := map[string]bool{}
	var dirs []string
	for _, p := range procs {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if !isClaudeDesktopProcess(args) {
			continue
		}
		if d := dataDirFromArgs(args); d != "" && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	return dirs
}

func openText(path string) error { return exec.Command("xdg-open", path).Start() }
func openLog(path string) error  { return exec.Command("xdg-open", path).Start() }

// showPage opens one of the helper's pages (Color Rules) in the default browser.
func showPage(url, title string) {
	cmd := exec.Command("xdg-open", url)
	if err := cmd.Start(); err != nil {
		logf("open %s: %v", title, err)
		return
	}
	go cmd.Wait()
}

// appModeDefault: started with no arguments inside a desktop session (double-click, app menu).
func appModeDefault() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

func desktopEntry(extra string) string {
	return fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Context Badge
Comment=Context size and idle time on every Claude session
Exec=%s app
Icon=context-badge
Terminal=false
Categories=Utility;Development;
%s`, desktopQuote(installedBin), extra)
}

func autostartEnabled() bool { return fileExists(autostartFile) }

func setAutostart(on bool) error {
	if !on {
		return os.Remove(autostartFile)
	}
	return writeAtomic(autostartFile, []byte(desktopEntry("X-GNOME-Autostart-enabled=true\n")), 0o644)
}

// installSelf copies the running binary to ~/.claude-ctx-badge/ctx-badge and adds the app-menu entry,
// the icon and (first time) the autostart entry.
func installSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	if exe != installedBin {
		if err := copyFile(exe, installedBin, 0o755); err != nil {
			return err
		}
	}
	if err := writeAtomic(iconFile, appIconPNG, 0o644); err != nil {
		return err
	}
	if err := writeAtomic(appEntryFile, []byte(desktopEntry("")), 0o644); err != nil {
		return err
	}
	if !fileExists(firstRunFlag) {
		if err := setAutostart(true); err != nil {
			return err
		}
		os.WriteFile(firstRunFlag, nil, 0o644)
	}
	return nil
}

// Automatic updates (update.go).
const updateAsset = "ctx-badge-linux-" + runtime.GOARCH

// installUpdate puts the downloaded program in the installed one's place.
func installUpdate(file, v string) error {
	if err := checkRuns(file, v); err != nil {
		return err
	}
	old := installedBin + ".old"
	if err := swap(installedBin, file, old); err != nil { // both are in ~/.claude-ctx-badge
		return err
	}
	os.Remove(old)
	return nil
}

// restartSelf starts the new version; it waits for this one to quit (runMenuBar).
func restartSelf() error { return startDetached(installedBin, "app") }

func removeDesktopFiles() {
	os.Remove(autostartFile)
	os.Remove(appEntryFile)
	os.Remove(iconFile)
}

// confirm asks with zenity or kdialog when one is installed; without either, it proceeds.
func confirm(title, text string) bool {
	if p, err := exec.LookPath("zenity"); err == nil {
		return exec.Command(p, "--question", "--title="+title, "--text="+text, "--width=380").Run() == nil
	}
	if p, err := exec.LookPath("kdialog"); err == nil {
		return exec.Command(p, "--title", title, "--yesno", text).Run() == nil
	}
	return true
}

// alert shows a message with zenity or kdialog when one is installed, and logs it.
func alert(title, text string) {
	logf("%s", text)
	if p, err := exec.LookPath("zenity"); err == nil {
		exec.Command(p, "--info", "--title="+title, "--text="+text, "--width=380").Run()
	} else if p, err := exec.LookPath("kdialog"); err == nil {
		exec.Command(p, "--title", title, "--msgbox", text).Run()
	}
}

func startDetached(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// install (command line): the same as opening the app the first time, then starts it.
func install() error {
	if len(profiles()) == 0 {
		return fmt.Errorf("no Claude desktop app data found in %s", dataRoot())
	}
	if helperUp() {
		return errors.New("Context Badge is already running (see its tray icon)")
	}
	if err := installSelf(); err != nil {
		return err
	}
	ok("Installed %s (starts at login; in your app menu as Context Badge)", installedBin)
	if err := startDetached(installedBin, "app"); err != nil {
		return err
	}
	for i := 0; i < 20 && !helperUp(); i++ {
		time.Sleep(500 * time.Millisecond)
	}
	if !helperUp() {
		return fmt.Errorf("it didn't start; see %s", logPath)
	}
	ok("Running. If Claude is open, %s to see the badges.", reopenHint)
	return nil
}

func uninstall() {
	exec.Command("pkill", "-f", installedBin+" app").Run()
	removeDesktopFiles()
	ok("Removed the autostart and app-menu entries")
	n, err := removeAllData()
	if err != nil {
		warn("%v", err)
		return
	}
	ok("Restored %d Claude file(s); %s to remove the badges", n, reopenHint)
	ok("Removed %s", stateDir)
}
