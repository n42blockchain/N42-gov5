package main

import "path/filepath"

// sameDevice reports whether a and b are on one volume.
func sameDevice(a, b string) bool {
	a, aerr := filepath.Abs(a)
	b, berr := filepath.Abs(b)
	return aerr != nil || berr != nil || filepath.VolumeName(a) == filepath.VolumeName(b)
}
