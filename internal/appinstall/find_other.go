//go:build !darwin && !windows

package appinstall

func find() Found {
	for _, p := range []string{"/opt/ChatGPT", "/opt/Codex"} {
		if exists(p) {
			return Found{State: Installed, Name: p[len("/opt/"):], Path: p}
		}
	}
	return Found{State: Missing}
}
