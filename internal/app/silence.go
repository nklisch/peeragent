package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// A running turn with no event for silentAfter is told to whoever launched it:
// a command that hangs otherwise reads as "running" for hours. A follower looks
// every silentLook.
var (
	silentAfter = time.Hour
	silentLook  = time.Minute
)

// heldCommand is the command a turn sits in, and since when it runs.
type heldCommand struct {
	Line  string
	Since time.Time
}

// tellSilence tells the job's launcher, once a silent stretch and however many
// followers it has, that its running turn is silent, and what it sits in. It
// returns the line it told, or "" where there was nothing to tell.
func (s *Service) tellSilence(ctx context.Context, req JobRequest) (string, error) {
	store := jobs.NewStore(req.CWD)
	job, err := store.Load(req.JobID)
	if err != nil {
		return "", err
	}
	progress, err := jobs.ReadProgress(job.LogPath)
	if err != nil {
		return "", err
	}
	last := job.CreatedAt
	if progress.At != nil {
		last = *progress.At
	}
	silent := time.Since(last)
	if jobs.IsTerminalStatus(job.Status) || silent < silentAfter {
		return "", nil
	}
	// The follower that makes the note tells it.
	note := filepath.Join(filepath.Dir(job.LogPath), fmt.Sprintf("silence-told-%d", last.UnixNano()))
	file, err := os.OpenFile(note, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	_ = file.Close()
	sits := "It runs no command of its own that this machine can name."
	if job.Worker != nil {
		if held, ok := commandSince(job.Worker.PID, last); ok {
			line := []rune(held.Line)
			if len(line) > 300 {
				line = append(line[:300], '…')
			}
			sits = fmt.Sprintf("It sits in this command, running for %s: %s.", age(time.Since(held.Since)), string(line))
		}
	}
	text := fmt.Sprintf("peeragent says this, not the agent: the turn is running and has had no event for %s (the last was %s at %s). %s "+
		"Nothing is wrong if you expect that. If not: peeragent --status %s reads it, peeragent --cancel %s ends it.",
		age(silent), cmp.Or(progress.Event, "its launch"), last.Local().Format("15:04"), sits, job.ID, job.ID)
	if _, err := s.Say(ctx, JobRequest{CWD: req.CWD, JobID: job.ID}, text); err != nil {
		return text, err
	}
	return text, nil
}

func age(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h %02d min", int(d.Hours()), int(d.Minutes())%60)
}
