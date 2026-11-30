//go:build !android

package config

import "os"

// linkConfigFile publishes name at the destination without replacing an
// existing file.
func linkConfigFile(l configFileLocation, name string) error {
	if l.root == nil {
		return os.Link(name, l.path)
	}
	return l.root.Link(name, l.path)
}
