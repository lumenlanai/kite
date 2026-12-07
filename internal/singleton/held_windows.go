//go:build windows

package singleton

import "os"

func noteHeld(*os.File) {}
func noteReleased()     {}
