//go:build linux || windows

package main

// The tray icon, pure Go. Linux: a StatusNotifierItem over D-Bus (KDE, Xfce, Cinnamon, Budgie, and GNOME
// with the AppIndicator extension, on by default in Ubuntu). Windows: the notification area.

import (
	"os"
	"time"

	"fyne.io/systray"
)

func runMenuBar() {
	logToFile()
	logf("Context Badge %s started", version)
	if justUpdated() != "" { // the version this one replaces is quitting
		for i := 0; i < 60 && helperUp(); i++ {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if helperUp() {
		alert("Context Badge", "Context Badge is already running: look for its icon by the clock or in the panel.")
		return
	}
	if err := installSelf(); err != nil {
		logf("install: %v", err)
	}
	if !trayAvailable() {
		// No desktop session (e.g. started over SSH): run without a tray icon.
		logf("no tray available; running without a tray icon")
		quitSelf = func() { os.Exit(0) }
		startBackground()
		select {}
	}
	quitSelf = systray.Quit
	systray.Run(onTrayReady, func() {})
}

func onTrayReady() {
	systray.SetIcon(trayIcon)
	systray.SetTooltip("Context Badge")

	title := systray.AddMenuItem("Context Badge "+version, "")
	title.Disable()
	line1 := systray.AddMenuItem("Starting…", "")
	line1.Disable()
	line2 := systray.AddMenuItem("", "")
	line2.Disable()
	line2.Hide()
	systray.AddSeparator()
	toggle := systray.AddMenuItem("Pause Badge", "Put Claude's original file back")
	edit := systray.AddMenuItem("Color Rules…", "Choose the context size and idle time for each color")
	showLog := systray.AddMenuItem("Show Log", "")
	systray.AddSeparator()
	login := systray.AddMenuItemCheckbox("Start at Login", "", autostartEnabled())
	autoUpdate := systray.AddMenuItemCheckbox("Update Automatically", "Checks GitHub every few hours and installs new versions", autoUpdateOn())
	uninst := systray.AddMenuItem("Uninstall…", "Restore Claude's file and remove Context Badge")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Quit Context Badge", "")

	wasPaused := false
	pushStatus = func(l1, l2 string, paused bool) {
		line1.SetTitle(l1)
		if l2 == "" {
			line2.Hide()
		} else {
			line2.SetTitle(l2)
			line2.Show()
		}
		if paused != wasPaused {
			wasPaused = paused
			if paused {
				toggle.SetTitle("Resume Badge")
				systray.SetIcon(trayIconPaused)
			} else {
				toggle.SetTitle("Pause Badge")
				systray.SetIcon(trayIcon)
			}
		}
	}
	startBackground()

	go func() {
		for {
			select {
			case <-toggle.ClickedCh:
				togglePause()
			case <-edit.ClickedCh:
				openColorRules()
			case <-showLog.ClickedCh:
				openLog(logPath)
			case <-login.ClickedCh:
				if err := setAutostart(!autostartEnabled()); err != nil {
					logf("autostart: %v", err)
				}
				if autostartEnabled() {
					login.Check()
				} else {
					login.Uncheck()
				}
			case <-autoUpdate.ClickedCh:
				setAutoUpdate(!autoUpdateOn())
				if autoUpdateOn() {
					autoUpdate.Check()
				} else {
					autoUpdate.Uncheck()
				}
				go updateStatus()
			case <-uninst.ClickedCh:
				if !confirm("Uninstall Context Badge?", uninstallText) {
					continue
				}
				os.WriteFile(offFlag, nil, 0o644) // no re-patching while Claude's files go back
				if _, err := removeAllData(); err != nil {
					logf("uninstall: %v", err)
					alert("Context Badge", "Not uninstalled yet: "+err.Error()+
						". Context Badge is paused until then; choose Uninstall again once Claude is closed.")
					go updateStatus()
					continue
				}
				removeDesktopFiles()
				systray.Quit()
			case <-quit.ClickedCh:
				systray.Quit()
			case <-time.After(time.Minute):
			}
		}
	}()
}
