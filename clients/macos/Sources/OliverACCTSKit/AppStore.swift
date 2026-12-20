import AppKit
import Foundation
import Observation
import ServiceManagement
@preconcurrency import UserNotifications

@MainActor
@Observable
public final class PopoverUIState {
    public var pendingLeaseSwitch: AccountSwitcherItem?
    public var confirmReturnLease = false
    public var swapFormOpen = false
    public var swapReason = ""
    public init() {}
}

@MainActor
@Observable
public final class SettingsUIState {
    public enum Tab: String, CaseIterable, Identifiable {
        case current = "当前"
        case environment = "环境"
        case settings = "设置"
        public var id: String { rawValue }
    }

    public var selectedTab: Tab = .current
    public var confirmLogout = false
    public var confirmRestore = false
    public var confirmReturnLease = false
    public var pendingLeaseSwitch: AccountSwitcherItem?
    public var pendingRemoveSlot: PersonalSlotMeta?
    public var swapFormOpen = false
    public var swapReason = ""
    public var swapFeedback: String?
    public init() {}
}

/// Self-update state: owned by AppStore so popover and settings share it.
@MainActor
@Observable
public final class UpdateUIState {
    /// Set only while a newer release is available.
    public var availableUpdate: UpdateCheckResult?
    public var lastResult: UpdateCheckResult?
    public var lastCheckedAt: Date?
    public var isChecking = false
    public var isApplying = false
    public var progress: UpdateProgress?
    public var errorMessage: String?
    /// True after a manual check that found nothing newer.
    public var showUpToDate = false
    public init() {}
}

@MainActor
@Observable
public final class LoginFormState {
    public var username: String = ""
    public var password: String = ""
    public var localError: String?
    public init() {}
}

@MainActor
@Observable
public final class AppStore {
    public var snapshot: LocalSnapshot = LocalSnapshot()
    public var helperReady: Bool = false
    public var busyAction: String? = nil
    public var switchingTargetId: String? = nil
    public var bannerError: String? = nil
    public var bannerNotice: String? = nil
    public var launchAtLogin: Bool = false

    // Long-lived view state owned by AppStore so SwiftUI re-renders never discard form input or open dialogs.
    public let popoverUI = PopoverUIState()
    public let settingsUI = SettingsUIState()
    public let loginForm = LoginFormState()
    public let updateUI = UpdateUIState()
    /// Bundle path, version, build and pid of this running app.
    public let runtime = AppRuntimeInfo.current()

    private let supervisor: HelperSupervisor
    private let client: AgentIPCClient
    private var started = false
    private var shuttingDown = false
    public private(set) var hasPreparedShutdown = false
    private var reconnectTask: Task<Void, Never>?
    private var reconnectAttempt: Int = 0
    private var updateLoopTask: Task<Void, Never>?
    private var lastNotifiedCertDays: Int?
    private var lastNotifiedGrantExpiryID: String?
    private var lastNotifiedConnection: String = ""

    public init(stateDir: String? = nil, socketPath: String? = nil) {
        self.supervisor = HelperSupervisor(stateDir: stateDir, socketPath: socketPath)
        self.client = AgentIPCClient(socketPath: supervisor.socketPath)
        self.launchAtLogin = Self.readLaunchAtLogin()
    }

    public func start() {
        guard !started else { return }
        started = true
        shuttingDown = false

        client.setHandlers(
            onSnapshot: { [weak self] snap in
                Task { @MainActor [weak self] in
                    self?.applySnapshot(snap)
                }
            },
            onDisconnect: { [weak self] in
                Task { @MainActor [weak self] in
                    guard let self, !self.shuttingDown else { return }
                    self.helperReady = false
                    self.scheduleReconnect()
                }
            }
        )
        client.setUpdateProgressHandler { [weak self] progress in
            Task { @MainActor [weak self] in
                guard let self, self.updateUI.isApplying else { return }
                self.updateUI.progress = progress
            }
        }

        launchAndConnect()
    }

    public func prepareShutdownAndQuit() async {
        guard !hasPreparedShutdown else { return }
        hasPreparedShutdown = true
        shuttingDown = true
        reconnectTask?.cancel()
        reconnectTask = nil
        if helperReady {
            _ = try? await client.callRaw(method: "prepare_shutdown", timeoutSeconds: 6)
        }
        shutdown()
    }

    public func shutdown() {
        shuttingDown = true
        reconnectTask?.cancel()
        reconnectTask = nil
        updateLoopTask?.cancel()
        updateLoopTask = nil
        client.disconnect()
        supervisor.stop()
    }

    private func launchAndConnect() {
        guard !shuttingDown else { return }
        reconnectTask?.cancel()
        reconnectTask = Task { [weak self] in
            guard let self else { return }
            // First try attaching to an already-running helper without blocking MainActor.
            do {
                try await self.client.connectAsync()
                self.helperReady = true
                self.reconnectAttempt = 0
                self.bannerError = nil
                await self.refreshSnapshot()
                self.startUpdateLoopIfNeeded()
                return
            } catch {
                // Helper not listening yet; start embedded helper.
            }

            do {
                try self.supervisor.start { [weak self] _ in
                    Task { @MainActor [weak self] in
                        guard let self, !self.shuttingDown else { return }
                        self.helperReady = false
                        self.scheduleReconnect()
                    }
                }
            } catch {
                self.bannerError = error.localizedDescription
                self.scheduleReconnect()
                return
            }

            for _ in 0..<40 {
                if Task.isCancelled || self.shuttingDown { return }
                do {
                    try await self.client.connectAsync()
                    self.helperReady = true
                    self.reconnectAttempt = 0
                    self.bannerError = nil
                    await self.refreshSnapshot()
                    self.startUpdateLoopIfNeeded()
                    return
                } catch {
                    try? await Task.sleep(nanoseconds: 150_000_000)
                }
            }
            self.bannerError = "后台服务连接超时，正在重试"
            self.scheduleReconnect()
        }
    }

    private func scheduleReconnect() {
        guard !shuttingDown else { return }
        reconnectTask?.cancel()
        let delays: [UInt64] = [1_000_000_000, 2_000_000_000, 5_000_000_000, 15_000_000_000]
        let idx = min(reconnectAttempt, delays.count - 1)
        reconnectAttempt += 1
        let delay = delays[idx]
        reconnectTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: delay)
            guard let self, !Task.isCancelled, !self.shuttingDown else { return }
            self.launchAndConnect()
        }
    }

    private func applySnapshot(_ snap: LocalSnapshot) {
        let prevConn = lastNotifiedConnection
        snapshot = snap
        lastNotifiedConnection = snap.connectionState
        if snap.connectionState == "online" {
            bannerError = nil
        }
        maybeNotify(prevConnection: prevConn, snap: snap)
    }

    public func refreshSnapshot() async {
        do {
            let snap = try await client.getSnapshot()
            applySnapshot(snap)
        } catch {
            bannerError = error.localizedDescription
        }
    }

    public func login(username: String, password: String) async -> Bool {
        let user = username.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !user.isEmpty else {
            bannerError = "请输入账号"
            return false
        }
        guard !password.isEmpty else {
            bannerError = "请输入密码"
            return false
        }
        struct LoginParams: Encodable, Sendable {
            let username: String
            let password: String
        }
        let params = LoginParams(username: user, password: password)
        return await runAction("login") {
            let snap = try await self.client.callSnapshot(method: "login", params: params)
            self.applySnapshot(snap)
            self.bannerNotice = "登录成功"
        }
    }

    public func logout() async {
        _ = await runAction("logout") {
            let snap = try await self.client.callSnapshot(method: "logout")
            self.applySnapshot(snap)
            self.bannerNotice = "已退出登录"
        }
    }

    public func pullNow() async {
        _ = await runAction("pull") {
            let snap = try await self.client.callSnapshot(method: "pull_now")
            self.applySnapshot(snap)
            self.bannerNotice = "已同步"
        }
    }

    public func switchAccount(to item: AccountSwitcherItem) async {
        guard !item.isActive else { return }
        switchingTargetId = item.id
        defer { switchingTargetId = nil }
        struct SwitchParams: Encodable, Sendable {
            let source: String
            let id: String
        }
        let params = SwitchParams(source: item.source.rawValue, id: item.targetId)
        _ = await runAction("switch") {
            let snap = try await self.client.callSnapshot(method: "switch_account", params: params)
            self.applySnapshot(snap)
            if snap.activeAccount.source == item.source.rawValue && snap.activeAccount.id == item.targetId {
                self.bannerNotice = "已切换到 \(item.title)"
            } else {
                self.bannerError = "目标账号尚未落盘，请稍后刷新"
            }
        }
    }

    /// Asks the platform to swap the managed-pool account. Returns true when the request was accepted.
    public func requestSwap(reason: String) async -> Bool {
        struct SwapParams: Encodable, Sendable { let reason: String }
        let params = SwapParams(reason: reason.trimmingCharacters(in: .whitespacesAndNewlines))
        return await runAction("swap") {
            let raw = try await self.client.callRaw(method: "request_swap", params: params, timeoutSeconds: 90)
            let resp = try JSONDecoder().decode(SwapIPCResult.self, from: raw)
            self.applySnapshot(resp.snapshot)
            self.bannerNotice = resp.message.isEmpty ? (resp.autoSwapped ? "已自动换号" : "已提交换号申请") : resp.message
        }
    }

    public func voluntaryReturn() async {
        _ = await runAction("return") {
            let snap = try await self.client.callSnapshot(method: "voluntary_return")
            self.applySnapshot(snap)
            self.bannerNotice = "已归还并恢复原登录"
        }
    }

    public func restorePersonal() async {
        _ = await runAction("restore") {
            let raw = try await self.client.callRaw(method: "restore_personal")
            struct Resp: Decodable { let restored: Bool; let snapshot: LocalSnapshot }
            if let resp = try? JSONDecoder().decode(Resp.self, from: raw) {
                self.applySnapshot(resp.snapshot)
                self.bannerNotice = resp.restored ? "已退出托管并恢复原登录" : "已清除托管状态"
            } else {
                await self.refreshSnapshot()
            }
        }
    }

    public func removePersonalSlot(id: String) async {
        struct RemoveParams: Encodable, Sendable { let id: String }
        _ = await runAction("remove_slot") {
            let snap = try await self.client.callSnapshot(method: "remove_personal_slot", params: RemoveParams(id: id))
            self.applySnapshot(snap)
            self.bannerNotice = "已移除本机账号"
        }
    }

    public func renewCert() async {
        _ = await runAction("renew") {
            let raw = try await self.client.callRaw(method: "renew_cert")
            struct Resp: Decodable { let snapshot: LocalSnapshot }
            if let resp = try? JSONDecoder().decode(Resp.self, from: raw) {
                self.applySnapshot(resp.snapshot)
            } else {
                await self.refreshSnapshot()
            }
            self.bannerNotice = "设备证书已续期"
        }
    }

    public func updateCodexHomes(_ homes: [String]) async {
        struct HomesParams: Encodable, Sendable { let homes: [String] }
        _ = await runAction("homes") {
            let snap = try await self.client.callSnapshot(method: "update_codex_homes", params: HomesParams(homes: homes))
            self.applySnapshot(snap)
            self.bannerNotice = "目录已更新"
        }
    }

    public func updatePreferences(notifyExpiry: Bool? = nil) async {
        struct PrefsParams: Encodable, Sendable {
            let notifyExpiry: Bool?
        }
        _ = await runAction("prefs") {
            let snap = try await self.client.callSnapshot(method: "update_preferences", params: PrefsParams(notifyExpiry: notifyExpiry))
            self.applySnapshot(snap)
        }
    }

    public func dismissDesktopHint() async {
        if let snap = try? await client.callSnapshot(method: "dismiss_desktop_hint") {
            applySnapshot(snap)
        }
    }

    public func exportDiagnosticsJSON() async -> String? {
        do {
            let data = try await client.callRaw(method: "export_diagnostics")
            if let obj = try? JSONSerialization.jsonObject(with: data),
               let pretty = try? JSONSerialization.data(withJSONObject: obj, options: [.prettyPrinted, .sortedKeys]),
               let text = String(data: pretty, encoding: .utf8) {
                return text
            }
            return String(data: data, encoding: .utf8)
        } catch {
            bannerError = error.localizedDescription
            return nil
        }
    }

    // MARK: - Self-update

    /// Checks 5 s after the helper first connects, then every 4 hours.
    private func startUpdateLoopIfNeeded() {
        guard updateLoopTask == nil, !shuttingDown else { return }
        updateLoopTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: 5_000_000_000)
            while !Task.isCancelled {
                await self?.checkForUpdates(manual: false)
                try? await Task.sleep(nanoseconds: 4 * 3600 * 1_000_000_000)
            }
        }
    }

    /// Asks the helper whether a newer release exists. Automatic checks stay
    /// silent on network errors; manual checks surface them.
    public func checkForUpdates(manual: Bool) async {
        guard helperReady, !shuttingDown, !updateUI.isChecking, !updateUI.isApplying else { return }
        updateUI.isChecking = true
        if manual {
            updateUI.errorMessage = nil
            updateUI.showUpToDate = false
        }
        defer { updateUI.isChecking = false }

        struct CheckParams: Encodable, Sendable {
            let appPath: String
            let currentVersion: String
            let currentBuild: Int
        }
        let params = CheckParams(appPath: runtime.bundlePath, currentVersion: runtime.version, currentBuild: runtime.build)
        do {
            let raw = try await client.callRaw(method: "check_update", params: params, timeoutSeconds: 30)
            let result = try JSONDecoder().decode(UpdateCheckResult.self, from: raw)
            updateUI.lastResult = result
            updateUI.lastCheckedAt = Date()
            updateUI.availableUpdate = result.available ? result : nil
            updateUI.showUpToDate = manual && !result.available
            updateUI.errorMessage = nil
        } catch {
            if manual {
                updateUI.errorMessage = error.localizedDescription
            }
        }
    }

    /// Downloads, verifies and stages the update in the helper, then quits so
    /// the detached swapper can replace the bundle and relaunch it.
    public func applyUpdate() async {
        guard helperReady, !updateUI.isApplying,
              let target = updateUI.availableUpdate, target.canSelfUpdate else { return }
        updateUI.isApplying = true
        updateUI.errorMessage = nil
        updateUI.progress = UpdateProgress(stage: "checking", percent: 0, detail: "正在检查更新…")

        struct ApplyParams: Encodable, Sendable {
            let appPath: String
            let currentVersion: String
            let currentBuild: Int
            let hostPid: Int32
        }
        let params = ApplyParams(
            appPath: runtime.bundlePath,
            currentVersion: runtime.version,
            currentBuild: runtime.build,
            hostPid: runtime.pid
        )
        do {
            let raw = try await client.callRaw(method: "apply_update", params: params, timeoutSeconds: 900)
            let result = try JSONDecoder().decode(ApplyUpdateResult.self, from: raw)
            guard result.relaunching else {
                updateUI.isApplying = false
                updateUI.progress = nil
                return
            }
            updateUI.progress = UpdateProgress(stage: "relaunching", percent: 100, detail: "正在重启更新…")
            // The helper already ran prepare_shutdown (Mode B lease parked).
            hasPreparedShutdown = true
            shutdown()
            NSApp.terminate(nil)
        } catch {
            updateUI.isApplying = false
            updateUI.progress = nil
            updateUI.errorMessage = error.localizedDescription
        }
    }

    public func toggleLaunchAtLogin(_ enabled: Bool) {
        guard Self.isAppBundle else {
            launchAtLogin = enabled
            return
        }
        do {
            if enabled {
                try SMAppService.mainApp.register()
            } else {
                try SMAppService.mainApp.unregister()
            }
            launchAtLogin = Self.readLaunchAtLogin()
        } catch {
            bannerError = "设置开机自启失败: \(error.localizedDescription)"
            launchAtLogin = Self.readLaunchAtLogin()
        }
    }

    private func runAction(_ name: String, work: () async throws -> Void) async -> Bool {
        busyAction = name
        bannerError = nil
        bannerNotice = nil
        defer { busyAction = nil }
        do {
            try await work()
            return true
        } catch {
            bannerError = error.localizedDescription
            return false
        }
    }

    private static var isAppBundle: Bool {
        Bundle.main.bundleURL.pathExtension == "app"
    }

    private static func readLaunchAtLogin() -> Bool {
        guard isAppBundle else { return false }
        return SMAppService.mainApp.status == .enabled
    }

    private func maybeNotify(prevConnection: String, snap: LocalSnapshot) {
        guard Self.isAppBundle, snap.enrolled, snap.config.notifyExpiry else { return }

        if snap.connectionState == "cert_expired" && prevConnection != "cert_expired" {
            sendNotification(title: "设备凭证已过期", body: "本地登录未受影响，请打开 Oliver ACCTS 重新登录。")
            return
        }
        if snap.connectionState == "revoked" && prevConnection != "revoked" {
            sendNotification(title: "登录已失效", body: "已清除托管登录并恢复原登录。")
            return
        }
        if snap.authMode == "mtls",
           snap.identity.exists,
           snap.identity.expired != true,
           let days = snap.identity.daysRemaining,
           days <= 14, days >= 0,
           lastNotifiedCertDays != days {
            lastNotifiedCertDays = days
            sendNotification(title: "设备证书即将过期", body: "剩余 \(days) 天，建议尽快续期。")
        }
        // Notify once per active grant when remaining time drops under 30 minutes.
        if !snap.grant.grantId.isEmpty,
           !snap.grant.endsAt.isEmpty,
           let ends = MinimalDisplay.parseISO8601(snap.grant.endsAt) {
            let rem = ends.timeIntervalSinceNow
            if rem > 0 && rem <= 30 * 60 && lastNotifiedGrantExpiryID != snap.grant.grantId {
                lastNotifiedGrantExpiryID = snap.grant.grantId
                let mins = max(1, Int(rem / 60))
                sendNotification(title: "当前授权即将到期", body: "剩余约 \(mins) 分钟。")
            }
        }
    }

    private func sendNotification(title: String, body: String) {
        Task {
            let center = UNUserNotificationCenter.current()
            let granted = (try? await center.requestAuthorization(options: [.alert, .sound])) ?? false
            guard granted else { return }
            let content = UNMutableNotificationContent()
            content.title = title
            content.body = body
            let req = UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil)
            try? await center.add(req)
        }
    }
}
