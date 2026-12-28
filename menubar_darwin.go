package main

/*
#cgo CFLAGS: -fobjc-arc -mmacosx-version-min=13.0
#cgo LDFLAGS: -framework AppKit -framework ServiceManagement -framework WebKit -mmacosx-version-min=13.0
#include <stdlib.h>
void runApp(const char *version);
void showWebWindow(const char *url, const char *title);
void setStatus(const char *l1, const char *l2, int paused);
int loginItemStatus(void);
int setLoginItem(int on);
void openLoginItemsSettings(void);
int ask(const char *title, const char *text, const char *yes, const char *no);
const char *bundlePath(void);
int moveToApplications(void);
void trashSelfAndQuit(void);
void quitApp(void);
*/
import "C"

import (
	"os"
	"runtime"
	"strings"
	"unsafe"
)

// Cocoa must run on the main thread.
func init() { runtime.LockOSThread() }

func runMenuBar() {
	logToFile()
	pushStatus = func(l1, l2 string, paused bool) {
		a, b := cs(l1), cs(l2)
		p := 0
		if paused {
			p = 1
		}
		C.setStatus(a, b, C.int(p))
		C.free(unsafe.Pointer(a))
		C.free(unsafe.Pointer(b))
	}
	quitSelf = func() { C.quitApp() }
	C.runApp(cs(version))
}

func cs(s string) *C.char { return C.CString(s) }

func ask(title, text, yes, no string) bool {
	t, x, y, n := cs(title), cs(text), cs(yes), cs(no)
	defer func() {
		for _, p := range []*C.char{t, x, y, n} {
			C.free(unsafe.Pointer(p))
		}
	}()
	return C.ask(t, x, y, n) == 1
}

// alert shows a message (from the menu, so on the main thread) and logs it.
func alert(title, text string) {
	logf("%s", text)
	ask(title, text, "OK", "")
}

// showPage shows one of the helper's pages (Color Rules) in a window of this app.
func showPage(url, title string) {
	u, t := cs(url), cs(title)
	C.showWebWindow(u, t)
	C.free(unsafe.Pointer(u))
	C.free(unsafe.Pointer(t))
}

//export goAppReady
func goAppReady() {
	logf("Context Badge %s started", version)
	justUpdated()
	removeLegacyAgents() // the app replaces the command-line helper (same port)
	if !fileExists(firstRunFlag) {
		if !strings.HasPrefix(C.GoString(C.bundlePath()), "/Applications/") &&
			ask("Move Context Badge to Applications?",
				"It starts at login from there. You can then delete the downloaded copy.", "Move", "Not Now") &&
			C.moveToApplications() == 1 {
			return // the copy in /Applications takes over
		}
		C.setLoginItem(1) // macOS shows "Login Item Added"
		os.WriteFile(firstRunFlag, nil, 0o644)
	}
	startBackground()
}

//export goMenuAction
func goMenuAction(tag C.int) {
	switch tag {
	case 0: // menu opened
		go updateStatus()
	case 1:
		togglePause()
	case 2: // Color Rules…, or the app opened again while it runs
		openColorRules()
	case 3: // open at login
		switch C.loginItemStatus() {
		case 1:
			C.setLoginItem(0)
		case 2:
			C.openLoginItemsSettings()
		default:
			C.setLoginItem(1)
		}
	case 4:
		if ask("Uninstall Context Badge?",
			"This puts Claude's original file back, removes the login item and its settings, and moves the app to the Trash. Quit and reopen Claude afterwards.",
			"Uninstall", "Cancel") {
			C.setLoginItem(0)
			removeAllData()
			C.trashSelfAndQuit()
		}
	case 5:
		C.quitApp()
	case 6:
		openLog(logPath)
	case 7: // update automatically
		setAutoUpdate(!autoUpdateOn())
	}
}

//export goAutoUpdateOn
func goAutoUpdateOn() C.int {
	if autoUpdateOn() {
		return 1
	}
	return 0
}
