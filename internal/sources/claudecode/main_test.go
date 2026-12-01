package claudecode

import (
	"os"
	"testing"

	"github.com/nedanwr/vario/internal/config"
)

func TestMain(m *testing.M) {
	// Keep the stored machine identifier out of the real Vario home.
	home, err := os.MkdirTemp("", "vario-claudecode-home")
	if err != nil {
		panic(err)
	}
	os.Setenv(config.EnvHome, home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
