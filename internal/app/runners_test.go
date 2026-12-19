package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestRefusedHeavySetLosesOnlyRefusedMembers(t *testing.T) {
	dir := fakeHeavy(t)
	// A batch refusal gives no individual answers. The process exit is
	// deliberately the same for both causes.
	script := `#!/bin/sh
case " $* " in
  *" 3 "*) code=wait_refused ;;
  *" 2 "*) code=not_found ;;
  *) echo '{"handles":[{"handle":"1","state":"succeeded","exit":0}]}' ; exit 0 ;;
esac
echo '{"type":"error","contract":{"kind":"Refused","cause":{"source":"heavy","code":"'$code'"}}}'
exit 125
`
	if err := os.WriteFile(filepath.Join(dir, "heavy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	set := jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{
		{Kind: RunnerHeavy, Handle: "1", Required: true},
		{Kind: RunnerHeavy, Handle: "2", Required: true},
		{Kind: RunnerHeavy, Handle: "3", Required: true},
	}}
	ends := strings.Join(WaitMembers(ctx, dir, set), "\n")
	for _, want := range []string{"#1 ended: succeeded", "#2 lost: not_found", "#3 lost: wait_refused"} {
		if !strings.Contains(ends, want) {
			t.Fatalf("missing %q in %q", want, ends)
		}
	}
}

func TestHeavyOutageIsNeverAMemberEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		back := time.Now().Add(2 * time.Minute)
		var notices []string
		w := heavyWaiter{
			run: func(context.Context, string, string, ...string) (int, string, string) {
				if time.Now().Before(back) {
					return 125, `{"type":"error","contract":{"kind":"Refused","cause":{"source":"heavy","code":"command","facts":{"message":"scheduler unreachable"}}}}`, ""
				}
				return 0, `{"handles":[{"handle":"3","state":"succeeded","exit":0}]}`, ""
			},
			say: func(line string) { notices = append(notices, line) },
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		ends := w.waitMembers(ctx, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: RunnerHeavy, Handle: "3", Required: true}}})
		if time.Now().Before(back) || len(ends) != 1 || !strings.Contains(ends[0], "#3 ended: succeeded") {
			t.Fatalf("wanted only the final result after recovery, got %q", ends)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "scheduler unreachable") {
			t.Fatalf("wanted one outage notice, got %q", notices)
		}
	})
}
