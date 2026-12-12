package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestCommandsRequireBackupDirectory checks that each command requires an explicit storage location.
func TestCommandsRequireBackupDirectory(t *testing.T) {
	for _, tc := range []struct{ command, flag string }{{"backup", "to"}, {"restore", "from"}} {
		t.Run(tc.command, func(t *testing.T) {
			cmd := New()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{tc.command, "--restart"})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.flag) {
				t.Fatalf("expected missing --%s, got %v", tc.flag, err)
			}
		})
	}
}
