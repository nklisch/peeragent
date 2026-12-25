package input

import "testing"

func TestClaudeCompressionTakesOnOrOff(t *testing.T) {
	for args, ok := range map[string]bool{"on": true, "off": true, "yes": false, "": false} {
		argv := []string{"claude-pool", "compression"}
		if args != "" {
			argv = append(argv, args)
		}
		req, err := Parse(argv, nil, fixedCWD)
		if (err == nil) != ok || ok && req.Pool.Name != args {
			t.Errorf("%q: %+v %v", args, req.Pool, err)
		}
	}
}

func TestCancelKeepsItsReason(t *testing.T) {
	id := "20261225T050354Z-57bbfef6"
	for want, argv := range map[string][]string{"given away": {"--cancel", id, "given away", "--cwd", "/tmp"}, "": {"--cancel", id, "--cwd", "/tmp"}} {
		req, err := Parse(argv, nil, fixedCWD)
		if err != nil || req.CancelJobID != id || req.TaskText != want {
			t.Errorf("%v: %q %v", argv, req.TaskText, err)
		}
	}
}
