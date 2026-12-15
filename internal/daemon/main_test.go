package daemon_test

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// A new state never reaches the developer's desktop keyring.
	_ = os.Unsetenv("DBUS_SESSION_BUS_ADDRESS")
	_ = os.Setenv("PCB_KEYCHAIN", "/nonexistent/pcb-test.keychain-db") // nor, on macOS, the login keychain
	os.Exit(m.Run())
}
