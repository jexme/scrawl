package settingsui

import (
	"errors"

	"github.com/jexme/scrawl/internal/hotkey"
	"github.com/jexme/scrawl/internal/update"
)

// Tests must not touch the user's GNOME and portal settings.
func init() {
	currentHotkey = func() string { return "" }
	hotkeyBinary = func() (string, error) { return "/test/bin/scrawl", nil }
	assignHotkey = func(accel, bin string) (hotkey.Result, error) { return hotkey.Result{}, nil }
	autostartOn = func() bool { return false }
	autostartEnable = func(string) error { return nil }
	autostartOff = func() error { return nil }
	startTray = func() {}
	checkUpdate = func() (update.Result, error) {
		return update.Result{}, errors.New("тест не ходит в сеть")
	}
	canInstall = func(update.Result) bool { return false }
	installUpdate = func(update.Result, func(string)) (string, error) {
		return "", errors.New("тест ничего не устанавливает")
	}
	x11Session = func() bool { return false }
	fontAvailable = func(string) bool { return true }
	grantPermission = func() error { return nil }
	setupMonitors = func(func(string)) (string, error) { return "", nil }
}
