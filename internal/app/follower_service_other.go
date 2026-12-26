//go:build !linux

package app

func defaultFollowerManager() FollowerManager { return noopFollowerManager{} }
