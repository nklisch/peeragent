package agypool

import "github.com/nklisch/peeragent/internal/accountpool"

// Notifier shows one desktop notification. Tests replace it.
var Notifier = accountpool.Notifier

func notification(event Event) (string, string) {
	return accountpool.Notification(Spec, event)
}
