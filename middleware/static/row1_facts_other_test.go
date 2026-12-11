//go:build !linux

package static

// row1Facts has nothing to report off Linux.
func row1Facts(string) (fsMagic int64, openat2 int) { return 0, 0 }
