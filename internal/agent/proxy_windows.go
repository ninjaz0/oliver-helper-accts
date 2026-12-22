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
	pac, _, _ := k.GetStringValue("AutoConfigURL")
	p := proxySettings{PAC: pac != ""}
	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enable == 0 {
		return p
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return p
	}
	override, _, _ := k.GetStringValue("ProxyOverride")
	cfg := parseWindowsProxy(server, override)
	cfg.PAC = p.PAC
	return cfg
}
