package claudecode

import (
	"os"

	"github.com/nedanwr/vario/internal/sources/localfs"
)

func machineID() string { return localfs.MachineID() }

func openShared(path string) (*os.File, error) { return localfs.OpenShared(path) }
