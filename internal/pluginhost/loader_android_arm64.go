//go:build android && !noplugin && arm64

package pluginhost

import _ "embed"

//go:embed plugin_shim_android_arm64
var androidPluginShimBinary []byte
