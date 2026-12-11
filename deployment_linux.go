package argvio

import (
	"fmt"
	"os"
	"syscall"
)

// detectServiceManager recognises a systemd service the way systemd
// documents it: JOURNAL_STREAM holds the device and inode of the stream
// connected to the journal, and the process's stderr is that stream. Shells
// in a terminal can inherit the variable, but their stderr is the terminal.
func detectServiceManager(getenv func(string) string) DeploymentKind {
	stream := getenv("JOURNAL_STREAM")
	if stream == "" {
		return ""
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(os.Stderr.Fd()), &st); err != nil {
		return ""
	}
	if fmt.Sprintf("%d:%d", st.Dev, st.Ino) == stream {
		return DeploymentSystemd
	}
	return ""
}
