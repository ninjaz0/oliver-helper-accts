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
	return ensureWebView2(webView2Installed, func(text string) bool {
		msg, _ := windows.UTF16PtrFromString(text)
		title, _ := windows.UTF16PtrFromString("缺少 WebView2 运行时")
		result, _ := windows.MessageBox(0, msg, title, 0x00000004|0x00000030|0x00010000)
		return result == 6
	}, func() error {
		verb, _ := windows.UTF16PtrFromString("open")
		target, _ := windows.UTF16PtrFromString(webView2DownloadURL)
		return windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
	})
}

func ensureWebView2(installed func() bool, ask func(string) bool, open func() error) bool {
	if installed() {
		return true
	}
	text := "Oliver ACCTS 需要 Microsoft Edge WebView2 运行时。是否打开微软官方下载页面？安装后请重新启动 Oliver ACCTS。"
	for ask(text) {
		if open() == nil {
			break
		}
		text = "无法打开浏览器。可按 Ctrl+C 复制本对话框文字，手动打开以下地址。\n" + webView2DownloadURL + "\n是否重试？"
	}
	return false
}

func validWebView2Version(pv string) bool {
	pv = strings.TrimSpace(pv)
	return pv != "" && pv != "0.0.0.0"
}
