//go:build !linux

package app

import "time"

func commandSince(int, time.Time) (heldCommand, bool) { return heldCommand{}, false }
