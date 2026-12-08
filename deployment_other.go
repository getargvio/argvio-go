//go:build !(linux || darwin || windows)

package argvio

// detectServiceManager recognises no service manager on other platforms.
func detectServiceManager(func(string) string) DeploymentKind {
	return ""
}
