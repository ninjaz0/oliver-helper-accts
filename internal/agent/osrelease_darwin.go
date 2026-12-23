package agent

import "golang.org/x/sys/unix"

func osRelease() string {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil || v == "" {
		return ""
	}
	return "Mac OS " + v
}
