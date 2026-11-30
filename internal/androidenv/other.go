//go:build !android

package androidenv

// Configure is a no-op on non-Android platforms.
func Configure() {}
