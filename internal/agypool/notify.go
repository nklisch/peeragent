package agypool

import "github.com/nklisch/peeragent/internal/accountpool"

// Notifier shows one desktop notification. Tests replace it.
var Notifier = accountpool.Notifier

func notable(prior []Event, event Event) bool {
	return accountpool.Notable(prior, event)
}

func notification(event Event) (string, string) {
	return accountpool.Notification(Spec, event)
}

func notify(cfg Config, prior, events []Event) {
	accountpool.Notify(Spec, cfg, prior, events)
}
