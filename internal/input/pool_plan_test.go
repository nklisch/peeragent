package input

import "testing"

func TestParsePoolPlan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr bool
		json    bool
		compare bool
	}{
		{"plain plan", []string{"agy-pool", "plan"}, false, false, false},
		{"plan json", []string{"agy-pool", "plan", "--json"}, false, true, false},
		{"plan compare", []string{"agy-pool", "plan", "--compare"}, false, false, true},
		{"control: rejects positional arg", []string{"agy-pool", "plan", "extra"}, true, false, false},
		{"control: rejects unknown flag", []string{"agy-pool", "plan", "--bogus"}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := Parse(tc.args, nil, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if req.Pool == nil || req.Pool.Command != "plan" || req.Pool.JSON != tc.json || req.Pool.Compare != tc.compare {
				t.Fatalf("got %+v", req.Pool)
			}
		})
	}
}
