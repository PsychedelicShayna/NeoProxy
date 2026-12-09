package cliproxy

import (
	"os"
	"testing"
)

// TestMain keeps the background models.dev refresh that Service.Run starts on
// the machine: the default catalog address is a refused loopback port, and
// tests that exercise the catalog point it at their own server.
func TestMain(m *testing.M) {
	setNeoPiModelsDevURL("http://127.0.0.1:1/models.json.zstd")
	os.Exit(m.Run())
}
