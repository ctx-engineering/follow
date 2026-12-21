package follow

import (
	"os"
	"syscall"
	"unsafe"
)

func isTerminal(file *os.File) bool {
	var term syscall.Termios
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&term)))
	return err == 0
}

// terminalSize returns the columns and rows of a terminal, or zeros.
func terminalSize(f *os.File) (int, int) {
	size := [4]uint16{}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return int(size[1]), int(size[0])
}
