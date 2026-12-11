package accountpool

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// Notifier shows one desktop notification. Tests replace it.
var Notifier = desktopNotify

// Notable says whether event is worth a notification given prior events.
func Notable(prior []Event, event Event) bool {
	switch event.Kind {
	case EventPoolSpent:
		for i := len(prior) - 1; i >= 0; i-- {
			earlier := prior[i]
			if earlier.Group != event.Group {
				continue
			}
			switch earlier.Kind {
			case EventActive, EventHandedOff:
				return true
			case EventPoolSpent:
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

// Notification returns the title and body for a notable event.
func Notification(spec *Spec, event Event) (string, string) {
	display := "Account"
	command := "agy-pool"
	if spec != nil {
		if spec.DisplayName != "" {
			display = spec.DisplayName
		}
		if spec.CommandName != "" {
			command = spec.CommandName
		}
	}
	switch event.Kind {
	case EventPoolSpent:
		body := fmt.Sprintf("Every account is spent for %s.", spec.groupLabel(event.Group))
		if !event.Until.IsZero() {
			body += " The first comes back at " + event.Until.Local().Format("Mon 15:04") + "."
		}
		return display + " accounts spent", body
	case EventNeedsVerify:
		return display + " account needs verifying", fmt.Sprintf("Google wants %s verified; then sign it in again from the accounts page.", event.Account)
	}
	return display + " account needs sign-in", fmt.Sprintf("%s needs signing in again: open the accounts page or run `peeragent %s login %s`.", event.Account, command, event.Account)
}

// Notify sends notifications for each notable event among events.
func Notify(spec *Spec, cfg Config, prior, events []Event) {
	if cfg.NotificationsOff {
		return
	}
	send := Notifier
	if spec != nil && spec.Notify != nil {
		send = spec.Notify
	}
	if send == nil {
		return
	}
	for i, event := range events {
		if Notable(append(prior[:len(prior):len(prior)], events[:i]...), event) {
			send(Notification(spec, event))
		}
	}
}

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
