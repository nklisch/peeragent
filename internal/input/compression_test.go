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
