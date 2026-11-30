//go:build !android

package store

import "os"

// publishGitCheckout publishes temp at name without replacing an existing file.
func publishGitCheckout(root *os.Root, temp, name string) (bool, error) {
	return false, root.Link(temp, name)
}
