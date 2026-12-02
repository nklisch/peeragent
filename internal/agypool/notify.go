package agypool

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// Notifications tell the designer, through the desktop's notifier, when
// every account is spent for a quota group and when an account needs signing
// in or verifying. Whichever process records the event sends it (a job's
// worker or the page's server), once: an event the recent history already
// holds, with nothing since that settled it, is not told again.

// Notifier shows one desktop notification. Tests replace it.
var Notifier = desktopNotify

// notable says whether event is worth a notification given the events
// recorded before it, oldest first.
func notable(prior []Event, event Event) bool {
	switch event.Kind {
	case EventPoolSpent:
		for i := len(prior) - 1; i >= 0; i-- {
			earlier := prior[i]
			if earlier.Group != event.Group {
				continue
			}
			switch earlier.Kind {
			case EventActive, EventHandedOff:
				// A job found an account in the group: the spell ended.
				return true
			case EventPoolSpent:
				// The same spell, unless it had already run out.
				return !earlier.Until.IsZero() && earlier.Until.Before(event.At)
			}
		}
		return true
	case EventNeedsSignIn, EventNeedsVerify:
		for i := len(prior) - 1; i >= 0; i-- {
			earlier := prior[i]
			if earlier.Account != event.Account {
				continue
			}
			switch earlier.Kind {
			case EventSignedIn, EventAdded, EventRemoved:
				return true
			case event.Kind:
				return false
			}
		}
		return true
	}
	return false
}

// notification is the title and body for a notable event.
func notification(event Event) (string, string) {
	switch event.Kind {
	case EventPoolSpent:
		body := fmt.Sprintf("Every account is spent for %s.", GroupLabel(event.Group))
		if !event.Until.IsZero() {
			body += " The first comes back at " + event.Until.Local().Format("Mon 15:04") + "."
		}
		return "Antigravity accounts spent", body
	case EventNeedsVerify:
		return "Antigravity account needs verifying", fmt.Sprintf("Google wants %s verified; then sign it in again from the accounts page.", event.Account)
	}
	return "Antigravity account needs sign-in", fmt.Sprintf("%s needs signing in again: open the accounts page or run `peeragent agy-pool login %s`.", event.Account, event.Account)
}

// notify tells each notable event among events, which follow prior.
func notify(cfg Config, prior, events []Event) {
	if cfg.NotificationsOff || Notifier == nil {
		return
	}
	for i, event := range events {
		if notable(append(prior[:len(prior):len(prior)], events[:i]...), event) {
			Notifier(notification(event))
		}
	}
}

// desktopNotify shows a notification with the platform's own notifier, and
// does nothing where none is found. It never waits for the notifier.
func desktopNotify(title, body string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("osascript", "-e", fmt.Sprintf("display notification %s with title %s", appleQuote(body), appleQuote(title)))
	case "windows":
		script := `[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] > $null;` +
			`$x = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02);` +
			`$t = $x.GetElementsByTagName('text'); $t.Item(0).AppendChild($x.CreateTextNode($env:PEERAGENT_NOTE_TITLE)) > $null;` +
			`$t.Item(1).AppendChild($x.CreateTextNode($env:PEERAGENT_NOTE_BODY)) > $null;` +
			`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('peeragent').Show([Windows.UI.Notifications.ToastNotification]::new($x))`
		cmd = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
		cmd.Env = append(cmd.Environ(), "PEERAGENT_NOTE_TITLE="+title, "PEERAGENT_NOTE_BODY="+body)
	default:
		path, err := exec.LookPath("notify-send")
		if err != nil {
			return
		}
		cmd = exec.Command(path, "--app-name=peeragent", title, body)
	}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

func appleQuote(text string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(text) + `"`
}
