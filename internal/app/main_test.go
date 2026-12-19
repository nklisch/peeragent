package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/testsupport"
	"github.com/nklisch/peeragent/internal/testsupport/terminalenv"
)

func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "heavy" {
		os.Exit(fakeHeavyMain())
	}
	if terminalenv.WriteTerminalEnvAgentSnapshot() {
		return
	}
	os.Exit(testsupport.RunWithPrivateState(m.Run))
}
