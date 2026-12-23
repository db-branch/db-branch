package httpapi

import (
	"os"
	"testing"
	"time"
)

// TestMain shortens package-level polling/forwarding waits for fast test execution.
// Tests that explicitly verify wait behavior override these variables locally and
// restore them via t.Cleanup.
func TestMain(m *testing.M) {
	origForward := ForwardWait
	origMCP := MCPPoll
	origPeer := PeerInstallPoll
	ForwardWait = 10 * time.Millisecond
	MCPPoll = time.Millisecond
	PeerInstallPoll = time.Millisecond
	code := m.Run()
	ForwardWait = origForward
	MCPPoll = origMCP
	PeerInstallPoll = origPeer
	os.Exit(code)
}
