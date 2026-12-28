package main

// Windows specifics. Claude keeps its data in %APPDATA%\Claude (installer) or
// %LOCALAPPDATA%\Claude-Data\<package> (Microsoft Store); running instances are found through their command
// lines; "start at login" is a value under HKCU\...\Run. The program is portable: it runs from wherever it
// is, as a GUI program (no console window). Claude's web cache here is a blockfile cache (blockfile.go).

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
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	reopenHint    = "quit Claude and open it again"
	quitKey       = ""
	uninstallText = "This puts Claude's original file back and removes Context Badge's settings and its start-at-login entry. Claude has to be closed for it. Afterwards you can delete the Context Badge program file."
	runKey        = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue      = "Context Badge"
)

var (
	//go:embed assets/tray.ico
	trayIcon []byte
	//go:embed assets/tray-paused.ico
	trayIconPaused []byte
)

func dataRoot() string { return os.Getenv("APPDATA") }

func dataDirCandidates() []string {
	appData, local := os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")
	var dirs []string
	for _, pattern := range []string{
		filepath.Join(appData, "Claude*"),        // the installer's Claude
		filepath.Join(local, "Claude-Data", "*"), // the Microsoft Store's Claude
		filepath.Join(local, "Claude*"),
		filepath.Join(local, "Packages", "*Claude*", "LocalCache", "Roaming", "Claude*"), // a packaged app's %APPDATA%
		filepath.Join(local, "Packages", "*Claude*", "LocalCache", "Local", "Claude*"),
	} {
		m, _ := filepath.Glob(pattern)
		dirs = append(dirs, m...)
	}
	return dirs
}

// pathKey: Windows paths compare without case.
func pathKey(p string) string { return strings.ToLower(filepath.Clean(p)) }

// profileLocked: a running Claude holds this data folder. Chromium keeps a "lockfile" there, which Windows
// deletes when Claude exits (even after a crash).
func profileLocked(dir string) bool { return fileExists(filepath.Join(dir, "lockfile")) }

// openExclusive opens a blockfile cache's index with no sharing: it fails while Claude (which opens it
// for reading and writing) has it, and keeps Claude from opening it while we change the cache.
func openExclusive(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errCacheInUse
		}
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// runningDataDirs returns the --user-data-dir of every running Claude (Electron passes it to all its
// processes), read from their command lines.
func runningDataDirs() []string {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	seen := map[string]bool{}
	var dirs []string
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		name := strings.ToLower(windows.UTF16ToString(pe.ExeFile[:]))
		if !strings.Contains(name, "claude") || !strings.HasSuffix(name, ".exe") {
			continue
		}
		line, err := commandLine(pe.ProcessID)
		if err != nil {
			continue
		}
		args, err := windows.DecomposeCommandLine(line)
		if err != nil || !isClaudeDesktopProcess(args) {
			continue
		}
		if d := dataDirFromArgs(args); d != "" && !seen[pathKey(d)] {
			seen[pathKey(d)] = true
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// commandLine reads another process's command line (Windows 8.1+; same user, no admin needed).
func commandLine(pid uint32) (string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]byte, 8192)
	for {
		var n uint32
		err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation,
			unsafe.Pointer(&buf[0]), uint32(len(buf)), &n)
		if err == nil {
			break
		}
		if int(n) <= len(buf) || n > 1<<20 {
			return "", err
		}
		buf = make([]byte, n)
	}
	return (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String(), nil
}

// Notepad, explicitly: told to "open" a .js file, Windows would run it with Windows Script Host.
func openText(path string) error { return exec.Command("notepad.exe", path).Start() }
func openLog(path string) error  { return exec.Command("notepad.exe", path).Start() }

// showPage opens one of the helper's pages (Color Rules) in a small window of its own: Edge's app mode,
// which has no tabs or address bar (Edge comes with Windows), or else the default browser.
func showPage(url, title string) {
	if edge := edgePath(); edge != "" {
		cmd := exec.Command(edge, "--app="+url, "--window-size=500,440", "--no-first-run")
		if err := cmd.Start(); err == nil {
			go cmd.Wait()
			return
		}
		logf("edge: couldn't start %s", edge)
	}
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	if err := cmd.Start(); err != nil {
		logf("open %s: %v", title, err)
		return
	}
	go cmd.Wait()
}

func edgePath() string {
	const appPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\msedge.exe`
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			k, err := registry.OpenKey(root, appPath, registry.QUERY_VALUE|view)
			if err != nil {
				continue
			}
			p, typ, err := k.GetStringValue("")
			k.Close()
			if err == nil && typ == registry.EXPAND_SZ {
				p, err = registry.ExpandString(p)
			}
			if p = strings.Trim(p, `"`); err == nil && fileExists(p) {
				return p
			}
		}
	}
	for _, dir := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		if p := filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe"); dir != "" && fileExists(p) {
			return p
		}
	}
	return ""
}

// appModeDefault: started without arguments (Explorer, the Start menu, login): run in the tray.
func appModeDefault() bool { return true }

func trayAvailable() bool { return true }

// attachConsole: this is a GUI program, so typed in a terminal its output would go nowhere; attach to the
// terminal it was started from (unless the output is already redirected to a file or pipe).
func attachConsole() {
	if h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil && h != 0 && h != windows.InvalidHandle {
		if h, err := windows.GetStdHandle(windows.STD_ERROR_HANDLE); err != nil || h == 0 || h == windows.InvalidHandle {
			os.Stderr = os.Stdout // e.g. `ContextBadge.exe status | more`: errors go along
		}
		return
	}
	attach := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole")
	if r, _, _ := attach.Call(uintptr(^uint32(0))); r == 0 { // ATTACH_PARENT_PROCESS
		return
	}
	f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil {
		windows.SetConsoleMode(windows.Handle(f.Fd()), mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
	os.Stdout, os.Stderr = f, f
	fmt.Println()
}

func autostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(runValue)
	return err == nil
}

// setAutostart starts this program at login (or stops that).
func setAutostart(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue(runValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(runValue, `"`+exe+`" app`)
}

// installSelf: the first run turns on start at login (for this copy, where it is); later runs keep that
// entry pointing at this copy, in case it moved.
func installSelf() error {
	go removeOldExe()
	if !fileExists(firstRunFlag) {
		if err := setAutostart(true); err != nil {
			return err
		}
		return os.WriteFile(firstRunFlag, nil, 0o644)
	}
	if autostartEnabled() {
		return setAutostart(true)
	}
	return nil
}

// Automatic updates (update.go).
var updateAsset = map[string]string{
	"amd64": "ContextBadge-windows-x64.exe", "arm64": "ContextBadge-windows-arm64.exe"}[runtime.GOARCH]

// installUpdate puts the downloaded program in this one's place, under this one's name. Windows doesn't let
// a running program's file be replaced, but it can be renamed.
func installUpdate(file, v string) error {
	if err := checkRuns(file, v); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	next := exe + ".new" // next to it: the download may be on another drive
	defer os.Remove(next)
	if err := copyFile(file, next, 0o755); err != nil {
		return err
	}
	return swap(exe, next, exe+".old")
}

// restartSelf starts the new version; it waits for this one to quit (runMenuBar).
func restartSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return startDetached(exe, "app")
}

// removeOldExe deletes what an update left behind, once the version it replaced has quit.
func removeOldExe() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	for i := 0; i < 30 && fileExists(exe+".old") && os.Remove(exe+".old") != nil; i++ {
		time.Sleep(time.Second)
	}
}

func removeDesktopFiles() {
	if err := setAutostart(false); err != nil {
		logf("autostart: %v", err)
	}
}

func messageBox(title, text string, flags uint32) int32 {
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(text)
	r, _ := windows.MessageBox(0, m, t, flags|windows.MB_SETFOREGROUND|windows.MB_TOPMOST)
	return r
}

func confirm(title, text string) bool {
	return messageBox(title, text, windows.MB_YESNO|windows.MB_ICONQUESTION) == 6 // IDYES
}

func alert(title, text string) {
	logf("%s", text)
	messageBox(title, text, windows.MB_OK|windows.MB_ICONINFORMATION)
}

func startDetached(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	return cmd.Start()
}

// stopOtherCopies ends other running copies of this program (same file name), e.g. the tray app.
func stopOtherCopies() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if pe.ProcessID == uint32(os.Getpid()) || !strings.EqualFold(windows.UTF16ToString(pe.ExeFile[:]), filepath.Base(exe)) {
			continue
		}
		if h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pe.ProcessID); err == nil {
			windows.TerminateProcess(h, 0)
			windows.CloseHandle(h)
		}
	}
}

// install (command line): the same as opening the program the first time.
func install() error {
	if len(profiles()) == 0 {
		return errors.New(`no Claude desktop app data found (looked in %APPDATA% and %LOCALAPPDATA%)`)
	}
	if helperUp() {
		return errors.New("Context Badge is already running (see its icon by the clock)")
	}
	if err := installSelf(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := startDetached(exe, "app"); err != nil {
		return err
	}
	for i := 0; i < 20 && !helperUp(); i++ {
		time.Sleep(500 * time.Millisecond)
	}
	if !helperUp() {
		return fmt.Errorf("it didn't start; see %s", logPath)
	}
	ok("Running, and starts at login. If Claude is open, %s to see the badges.", reopenHint)
	return nil
}

func uninstall() {
	stopOtherCopies()
	os.WriteFile(offFlag, nil, 0o644)
	n, err := removeAllData()
	if err != nil {
		warn("%v. Context Badge is paused; run this again once Claude is closed.", err)
		return
	}
	removeDesktopFiles()
	ok("Restored %d Claude file(s); %s to remove the badges", n, reopenHint)
	ok("Removed %s and the start-at-login entry. You can delete this program now.", stateDir)
}
