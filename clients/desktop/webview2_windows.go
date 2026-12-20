package main

import (
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// webView2ClientID is the Evergreen WebView2 Runtime's EdgeUpdate client GUID.
const webView2ClientID = `{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`

// webView2DownloadURL is Microsoft's Evergreen bootstrapper download page.
const webView2DownloadURL = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"

// webView2Keys are the documented registration locations of the Evergreen runtime
// (per-machine on 64-bit Windows, per-machine on 32-bit/ARM layouts, per-user).
var webView2Keys = []struct {
	root registry.Key
	path string
}{
	{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\` + webView2ClientID},
	{registry.CURRENT_USER, `SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\` + webView2ClientID},
	{registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\EdgeUpdate\Clients\` + webView2ClientID},
	{registry.CURRENT_USER, `SOFTWARE\Microsoft\EdgeUpdate\Clients\` + webView2ClientID},
}

// webView2Installed reports whether any registration carries a real version ("pv").
func webView2Installed() bool {
	for _, k := range webView2Keys {
		key, err := registry.OpenKey(k.root, k.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		pv, _, err := key.GetStringValue("pv")
		key.Close()
		if err == nil && validWebView2Version(pv) {
			return true
		}
	}
	return false
}

// checkWebView2Runtime runs before application.New. When the runtime is missing it
// explains the problem in a native message box, optionally opens Microsoft's download
// page, and returns false so main exits cleanly instead of crashing inside WebView2.
func checkWebView2Runtime() bool {
	if webView2Installed() {
		return true
	}
	const (
		mbYesNo         = 0x00000004
		mbIconWarning   = 0x00000030
		mbSetForeground = 0x00010000
		idYes           = 6
	)
	text := "Oliver ACCTS 需要 Microsoft Edge WebView2 运行时来显示界面，但这台电脑上还没有安装。\n\n" +
		"点击“是”打开微软官方下载页面，安装完成后再重新打开 Oliver ACCTS。"
	caption := "缺少 WebView2 运行时"
	textPtr, _ := windows.UTF16PtrFromString(text)
	captionPtr, _ := windows.UTF16PtrFromString(caption)
	ret, _ := windows.MessageBox(0, textPtr, captionPtr, mbYesNo|mbIconWarning|mbSetForeground)
	if ret == idYes {
		verb, _ := windows.UTF16PtrFromString("open")
		target, _ := windows.UTF16PtrFromString(webView2DownloadURL)
		_ = windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
	}
	return false
}

func validWebView2Version(pv string) bool {
	pv = strings.TrimSpace(pv)
	return pv != "" && pv != "0.0.0.0"
}
