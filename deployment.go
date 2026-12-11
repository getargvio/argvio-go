package argvio

import "os"

// DeploymentKind is what runs a long-running process, sent on
// cli.service.started as AttrDeploymentKind. The values are the server's
// cli.deployment.kind enum.
type DeploymentKind string

const (
	DeploymentKubernetes     DeploymentKind = "kubernetes"
	DeploymentContainer      DeploymentKind = "container"
	DeploymentSystemd        DeploymentKind = "systemd"
	DeploymentLaunchd        DeploymentKind = "launchd"
	DeploymentWindowsService DeploymentKind = "windows_service"
	DeploymentUnmanaged      DeploymentKind = "unmanaged"
)

func (k DeploymentKind) valid() bool {
	switch k {
	case DeploymentKubernetes, DeploymentContainer, DeploymentSystemd, DeploymentLaunchd,
		DeploymentWindowsService, DeploymentUnmanaged:
		return true
	}
	return false
}

// DetectDeployment reports what runs the current process, from the
// environment and a few file checks, without reading any value it would
// send: a Kubernetes pod (KUBERNETES_SERVICE_HOST is set), another
// container (/.dockerenv, /run/.containerenv or the container variable
// systemd-nspawn and Podman set), a systemd service (its stderr is the
// journal stream systemd announces in JOURNAL_STREAM), a launchd job (the
// parent is launchd), a Windows service, or none of these.
func DetectDeployment() DeploymentKind {
	return detectDeployment(os.Getenv, fileExists)
}

// detectDeployment is DetectDeployment with its inputs injectable for tests.
func detectDeployment(getenv func(string) string, exists func(string) bool) DeploymentKind {
	switch {
	case getenv("KUBERNETES_SERVICE_HOST") != "":
		return DeploymentKubernetes
	case exists("/.dockerenv") || exists("/run/.containerenv") || getenv("container") != "":
		return DeploymentContainer
	}
	if k := detectServiceManager(getenv); k != "" {
		return k
	}
	return DeploymentUnmanaged
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
