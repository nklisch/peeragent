package app

import (
	"testing"

	"github.com/nklisch/peeragent/internal/input"
)

func TestUnreadResumeCannotReopenAMovedTurn(t *testing.T) {
	for _, state := range []string{"canceled", "followed", "parked"} {
		t.Run(state, func(t *testing.T) {
			cwd := t.TempDir()
			writeWaitSpec(t, cwd, 1)
			parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + cwd}, nil, false)
			launcher := &finishingLauncher{}
			s := NewService(Options{Launcher: launcher})
			req := JobRequest{CWD: cwd, JobID: parked.ID}
			if _, err := s.TellWithReceipt(t.Context(), req, "", "please wake"); err != nil {
				t.Fatal(err)
			}
			// The CLI saw unread mail before the session launch lock became available.
			d := normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, Resume: parked.Session(), TaskText: "read messages"})
			d.UnreadJobID = parked.ID
			switch state {
			case "canceled":
				if _, err := s.CancelJob(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			case "followed":
				writeWaitResult(t, cwd, "1", "true", "ready")
				if _, code, err := s.Follow(t.Context(), WaitRequest{CWD: cwd, JobID: parked.ID}); err != nil || code != 0 {
					t.Fatalf("follow: %v %d", err, code)
				}
			}
			before := launcher.count()
			_, err := s.Launch(t.Context(), d)
			if state == "parked" {
				if err != nil || launcher.count() != 1 || launcher.started[0].Spec.Returns != parked.Spec.Returns {
					t.Fatalf("lost parked report: %v %d", err, launcher.count())
				}
			} else if err == nil || launcher.count() != before {
				t.Fatalf("reopened %s job: %v %d launches", state, err, launcher.count())
			}
		})
	}
}
