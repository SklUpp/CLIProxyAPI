package tui

import (
	"os/exec"
	"runtime"
)

// openBrowser opens the specified URL in the user's default browser.
func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "linux":
		return exec.Command("xdg-open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "android":
		start := func(cmd *exec.Cmd) error {
			if errStart := cmd.Start(); errStart != nil {
				return errStart
			}
			go func() { _ = cmd.Wait() }()
			return nil
		}
		if bin, err := exec.LookPath("termux-open-url"); err == nil {
			return start(exec.Command(bin, url))
		}
		if bin, err := exec.LookPath("am"); err == nil {
			return start(exec.Command(bin, "start", "-a", "android.intent.action.VIEW", "-d", url))
		}
		if bin, err := exec.LookPath("xdg-open"); err == nil {
			return start(exec.Command(bin, url))
		}
		return exec.ErrNotFound
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
