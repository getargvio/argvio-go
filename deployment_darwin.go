package argvio

import "os"

// detectServiceManager recognises a launchd job: launchd (pid 1) started the
// process directly. A process started from a terminal has the shell as its
// parent.
func detectServiceManager(func(string) string) DeploymentKind {
	if os.Getppid() == 1 {
		return DeploymentLaunchd
	}
	return ""
}
