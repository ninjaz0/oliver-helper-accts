import AppKit
import OliverACCTSKit
import SwiftUI

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    let store = AppStore()

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
        // Start embedded accts-agent helper immediately on launch (including Login Item startup).
        store.start()
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if store.hasPreparedShutdown {
            return .terminateNow
        }
        Task { @MainActor in
            await store.prepareShutdownAndQuit()
            NSApp.reply(toApplicationShouldTerminate: true)
        }
        return .terminateLater
    }

    func applicationWillTerminate(_ notification: Notification) {
        store.shutdown()
    }
}

@main
struct OliverACCTSApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate

    var body: some Scene {
        MenuBarExtra {
            MenuBarPopoverView(store: delegate.store)
        } label: {
            Image(systemName: MinimalDisplay.menuBarSymbol(for: delegate.store.snapshot))
                .accessibilityLabel("Oliver ACCTS")
        }
        .menuBarExtraStyle(.window)

        Window("Oliver ACCTS", id: "settings") {
            SettingsWindowView(store: delegate.store)
                .onAppear {
                    NSApp.activate(ignoringOtherApps: true)
                }
        }
        .windowResizability(.contentSize)
        .defaultSize(width: 560, height: 440)

        Window("登录", id: "login") {
            LoginWindowView(store: delegate.store)
                .onAppear {
                    NSApp.activate(ignoringOtherApps: true)
                }
        }
        .windowResizability(.contentSize)
        .defaultSize(width: 340, height: 260)
    }
}
