//go:build !linux

package agypool

import "errors"

// quotaUnreadable says why this host reads no quota from agy.
const quotaUnreadable = "this host reads no quota from agy: finding agy's ports is built for Linux only; the pool learns quota from its jobs' stops"

func listeningPorts(int) ([]int, error) { return nil, errors.New(quotaUnreadable) }
