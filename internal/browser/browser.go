// Package browser provides cross-platform functionality for opening URLs in the default web browser.
// It abstracts the underlying operating system commands and provides a simple interface.
package browser

import (
	"fmt"
	"os/exec"
	"runtime"

	log "github.com/sirupsen/logrus"
	"github.com/skratchdot/open-golang/open"
)

// OpenURL opens the specified URL in the default web browser.
// It first attempts to use a platform-agnostic library and falls back to
// platform-specific commands if that fails.
//
// Parameters:
//   - url: The URL to open.
//
// Returns:
//   - An error if the URL cannot be opened, otherwise nil.
func OpenURL(url string) error {
	fmt.Printf("Attempting to open URL in browser: %s\n", url)

	// Skip open-golang on Android; it is unreliable under Termux/Bionic.
	if runtime.GOOS != "android" {
		err := open.Run(url)
		if err == nil {
			log.Debug("Successfully opened URL using open-golang library")
			return nil
		}
		log.Debugf("open-golang failed: %v, trying platform-specific commands", err)
	}

	return openURLPlatformSpecific(url)
}

func browserCandidates(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"open"}
	case "windows":
		return []string{"rundll32"}
	case "linux":
		return []string{"xdg-open", "x-www-browser", "www-browser", "firefox", "chromium", "google-chrome"}
	case "android":
		return []string{"termux-open-url", "am", "xdg-open"}
	default:
		return nil
	}
}

func browserCommand(candidate, url string) *exec.Cmd {
	switch candidate {
	case "am":
		return exec.Command("am", "start", "-a", "android.intent.action.VIEW", "-d", url)
	case "rundll32":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return exec.Command(candidate, url)
	}
}

// openURLPlatformSpecific is a helper function that opens a URL using OS-specific commands.
// This serves as a fallback mechanism for OpenURL.
//
// Parameters:
//   - url: The URL to open.
//
// Returns:
//   - An error if the URL cannot be opened, otherwise nil.
func openURLPlatformSpecific(url string) error {
	candidates := browserCandidates(runtime.GOOS)
	if len(candidates) == 0 {
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}

	var cmd *exec.Cmd
	for _, candidate := range candidates {
		if _, err := exec.LookPath(candidate); err == nil {
			cmd = browserCommand(candidate, url)
			break
		}
	}
	if cmd == nil {
		return fmt.Errorf("no suitable browser found on %s system", runtime.GOOS)
	}

	log.Debugf("Running command: %s %v", cmd.Path, cmd.Args[1:])
	err := cmd.Start()
	if err != nil {
		return fmt.Errorf("failed to start browser command: %w", err)
	}

	log.Debug("Successfully opened URL using platform-specific command")
	return nil
}

// IsAvailable checks if the system has a command available to open a web browser.
// It verifies the presence of necessary commands for the current operating system.
//
// Returns:
//   - true if a browser can be opened, false otherwise.
func IsAvailable() bool {
	// Skip open-golang probe on Android; it is unreliable under Termux/Bionic.
	if runtime.GOOS != "android" {
		if testErr := open.Run("about:blank"); testErr == nil {
			return true
		}
	}

	for _, candidate := range browserCandidates(runtime.GOOS) {
		if _, err := exec.LookPath(candidate); err == nil {
			return true
		}
	}
	return false
}

// GetPlatformInfo returns a map containing details about the current platform's
// browser opening capabilities, including the OS, architecture, and available commands.
//
// Returns:
//   - A map with platform-specific browser support information.
func GetPlatformInfo() map[string]interface{} {
	info := map[string]interface{}{
		"os":        runtime.GOOS,
		"arch":      runtime.GOARCH,
		"available": IsAvailable(),
	}

	candidates := browserCandidates(runtime.GOOS)
	switch runtime.GOOS {
	case "darwin":
		if len(candidates) > 0 {
			info["default_command"] = candidates[0]
		}
	case "windows":
		if len(candidates) > 0 {
			info["default_command"] = candidates[0]
		}
	case "linux", "android":
		var availableBrowsers []string
		for _, candidate := range candidates {
			if _, err := exec.LookPath(candidate); err == nil {
				availableBrowsers = append(availableBrowsers, candidate)
			}
		}
		info["available_browsers"] = availableBrowsers
		if len(availableBrowsers) > 0 {
			info["default_command"] = availableBrowsers[0]
		}
	}

	return info
}
