//go:build !windows

package singleton

import "os"

func noteHeld(f *os.File) { heldFD = f.Fd() }
func noteReleased()       { heldFD = 0 }
