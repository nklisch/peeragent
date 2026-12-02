//go:build !linux && !darwin && !windows

package gemini

import "os"

// withoutEcho cannot turn echo off here.
func withoutEcho(*os.File) (func(), bool) { return nil, false }
