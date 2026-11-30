//go:build android

package tui

import (
	"fmt"
	"os/exec"
	"strings"
)

func writeClipboard(text string) error {
	bin, err := exec.LookPath("termux-clipboard-set")
	if err != nil {
		return fmt.Errorf("termux-clipboard-set not found: %w", err)
	}
	cmd := exec.Command(bin)
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("termux-clipboard-set: %w", err)
	}
	return nil
}
