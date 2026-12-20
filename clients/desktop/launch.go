package main

// silentLaunchArg marks a launch the user did not start by hand: the Windows
// login (HKCU\…\Run) entry and the macOS update handoff relaunch pass it, so the
// shell starts in the tray without popping the main panel.
const silentLaunchArg = "--silent-launch"

// hasSilentArg reports whether args (os.Args or a second instance's argv)
// contain silentLaunchArg.
func hasSilentArg(args []string) bool {
	for _, a := range args {
		if a == silentLaunchArg {
			return true
		}
	}
	return false
}

// revealOnLaunch decides whether a fresh process should show the main panel.
// Opening the app by hand (Finder, Launchpad, Spotlight, Explorer, Start menu, a
// shortcut) must show it, because the tray icon may be hidden by the notch, a
// crowded menu bar or the Windows overflow area. Login launches and update
// relaunches stay silent.
func revealOnLaunch(args []string, loginItem bool) bool {
	return !loginItem && !hasSilentArg(args)
}
