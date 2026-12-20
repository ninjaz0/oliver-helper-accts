//go:build windows

package agent

import "golang.org/x/sys/windows/registry"

// readSystemProxy reads the manual proxy of the current user from
// HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings.
func readSystemProxy() proxySettings {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return proxySettings{}
	}
	defer k.Close()
	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enable == 0 {
		return proxySettings{}
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return proxySettings{}
	}
	override, _, _ := k.GetStringValue("ProxyOverride")
	return parseWindowsProxy(server, override)
}
