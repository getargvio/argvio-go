package argvio

import "golang.org/x/sys/windows/svc"

// detectServiceManager recognises a process the Windows service control
// manager started.
func detectServiceManager(func(string) string) DeploymentKind {
	if ok, err := svc.IsWindowsService(); err == nil && ok {
		return DeploymentWindowsService
	}
	return ""
}
