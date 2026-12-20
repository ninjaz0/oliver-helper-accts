import AppKit
import OliverACCTSKit
import SwiftUI
import UniformTypeIdentifiers

struct SettingsWindowView: View {
    @Bindable var store: AppStore
    @Environment(\.openWindow) private var openWindow

    private var snap: LocalSnapshot { store.snapshot }
    private var cloudItems: [AccountSwitcherItem] {
        MinimalDisplay.switcherItems(for: snap).filter { $0.source == .cloud }
    }
    private var hasActiveLease: Bool {
        (snap.grant.mode == "lease" && !snap.grant.grantId.isEmpty) || snap.hasPendingUpload
    }

    var body: some View {
        @Bindable var ui = store.settingsUI

        VStack(spacing: 0) {
            Picker("", selection: $ui.selectedTab) {
                ForEach(SettingsUIState.Tab.allCases) { tab in
                    Text(tab.rawValue).tag(tab)
                }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .padding(.horizontal, 18)
            .padding(.top, 14)
            .padding(.bottom, 10)

            Divider()

            Group {
                switch ui.selectedTab {
                case .current:
                    currentTab
                case .environment:
                    environmentTab
                case .settings:
                    settingsTab
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
        .frame(width: 520, height: 390)
        .onAppear {
            Task { await store.refreshSnapshot() }
        }
        .alert("退出登录？", isPresented: $ui.confirmLogout) {
            Button("取消", role: .cancel) {}
            Button("退出登录", role: .destructive) {
                Task { await store.logout() }
            }
        } message: {
            Text("退出后将恢复原登录并释放当前设备名额。")
        }
        .alert("恢复原登录？", isPresented: $ui.confirmRestore) {
            Button("取消", role: .cancel) {}
            Button("恢复") {
                Task { await store.restorePersonal() }
            }
        } message: {
            Text("将退出当前托管并恢复接管前的本机登录。")
        }
        .alert("归还 B 模式租约？", isPresented: $ui.confirmReturnLease) {
            Button("取消", role: .cancel) {}
            Button("确认归还") {
                Task { await store.voluntaryReturn() }
            }
        } message: {
            Text("将上传最新凭据并恢复原登录。")
        }
        .alert(
            "切换将先归还当前 B 模式租约",
            isPresented: Binding(
                get: { ui.pendingLeaseSwitch != nil },
                set: { if !$0 { ui.pendingLeaseSwitch = nil } }
            )
        ) {
            Button("取消", role: .cancel) { ui.pendingLeaseSwitch = nil }
            Button("归还并切换") {
                if let target = ui.pendingLeaseSwitch {
                    ui.pendingLeaseSwitch = nil
                    Task { await store.switchAccount(to: target) }
                }
            }
        } message: {
            Text("将先归还当前 B 模式租约，再切换到目标账号。")
        }
        .alert(
            "移除已保存的本机账号？",
            isPresented: Binding(
                get: { ui.pendingRemoveSlot != nil },
                set: { if !$0 { ui.pendingRemoveSlot = nil } }
            )
        ) {
            Button("取消", role: .cancel) { ui.pendingRemoveSlot = nil }
            Button("移除", role: .destructive) {
                if let slot = ui.pendingRemoveSlot {
                    ui.pendingRemoveSlot = nil
                    Task { await store.removePersonalSlot(id: slot.id) }
                }
            }
        } message: {
            Text("移除后将删除该槽位在本地保存的登录副本。")
        }
    }

    // MARK: - Managed-pool swap

    private var swapState: SwapControlState { MinimalDisplay.swapControlState(for: snap) }

    private var swapForm: some View {
        @Bindable var ui = store.settingsUI
        return HStack(spacing: 8) {
            TextField("原因（可选）", text: $ui.swapReason)
                .textFieldStyle(.roundedBorder)
                .font(.caption)
            Button("取消") { ui.swapFormOpen = false }
                .controlSize(.small)
            Button("提交") {
                let reason = ui.swapReason
                Task {
                    let ok = await store.requestSwap(reason: reason)
                    let form = store.settingsUI
                    form.swapFeedback = ok ? store.bannerNotice : store.bannerError
                    if ok {
                        form.swapFormOpen = false
                        form.swapReason = ""
                    }
                }
            }
            .buttonStyle(.borderedProminent)
            .controlSize(.small)
            .disabled(store.busyAction != nil)
        }
        .padding(8)
        .background(Color.secondary.opacity(0.08))
        .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    // MARK: - Tab 1: 当前

    private var currentTab: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                HStack {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(MinimalDisplay.deviceDisplayName(for: snap))
                            .font(.headline)
                        Text(statusSummaryLine)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        if snap.offlineWiped {
                            Text("已断线，暂清托管登录，重连后自动恢复。")
                                .font(.caption)
                                .foregroundStyle(.orange)
                        }
                    }
                    Spacer()
                    if !snap.enrolled {
                        Button("登录") {
                            openWindow(id: "login")
                            NSApp.activate(ignoringOtherApps: true)
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                    } else {
                        Button("刷新") {
                            Task { await store.pullNow() }
                        }
                        .controlSize(.small)
                        .disabled(store.busyAction != nil)
                    }
                }

                VStack(alignment: .leading, spacing: 6) {
                    HStack {
                        Text("云端账号")
                            .font(.subheadline.weight(.medium))
                        Spacer()
                        if let label = swapState.label {
                            Button(label) {
                                store.settingsUI.swapReason = ""
                                store.settingsUI.swapFeedback = nil
                                store.settingsUI.swapFormOpen = true
                            }
                            .controlSize(.small)
                            .disabled(swapState != .available || store.busyAction != nil)
                        }
                    }

                    if store.settingsUI.swapFormOpen && swapState == .available {
                        swapForm
                    } else if let feedback = store.settingsUI.swapFeedback, !feedback.isEmpty {
                        Text(feedback)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }

                    if cloudItems.isEmpty {
                        Text(snap.enrolled ? "暂无分配的云端账号。" : "登录后自动同步。")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .padding(.vertical, 4)
                    } else {
                        VStack(spacing: 4) {
                            ForEach(cloudItems) { item in
                                HStack(spacing: 8) {
                                    Image(systemName: item.isActive ? "checkmark.circle.fill" : "circle")
                                        .font(.caption)
                                        .foregroundStyle(item.isActive ? Color.accentColor : Color.secondary)
                                    VStack(alignment: .leading, spacing: 1) {
                                        HStack(spacing: 6) {
                                            Text(item.title)
                                                .font(.subheadline.weight(item.isActive ? .medium : .regular))
                                                .lineLimit(1)
                                                .truncationMode(.middle)
                                            Text(item.tag)
                                                .font(.caption2.weight(.medium))
                                                .padding(.horizontal, 5)
                                                .padding(.vertical, 1)
                                                .background(item.isLease ? Color.green.opacity(0.15) : Color.accentColor.opacity(0.14))
                                                .foregroundStyle(item.isLease ? .green : .accentColor)
                                                .clipShape(RoundedRectangle(cornerRadius: 4))
                                        }
                                        let meta = [item.subtitle, item.remaining].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · ")
                                        if !meta.isEmpty {
                                            Text(meta)
                                                .font(.caption2)
                                                .foregroundStyle(.secondary)
                                        }
                                    }
                                    Spacer()
                                    if item.isActive {
                                        if item.isLease {
                                            Button("归还") {
                                                store.settingsUI.confirmReturnLease = true
                                            }
                                            .controlSize(.small)
                                            .disabled(store.busyAction != nil)
                                        } else {
                                            Button("退出托管") {
                                                store.settingsUI.confirmRestore = true
                                            }
                                            .controlSize(.small)
                                            .disabled(store.busyAction != nil)
                                        }
                                    } else {
                                        Button("切换") {
                                            if hasActiveLease {
                                                store.settingsUI.pendingLeaseSwitch = item
                                            } else {
                                                Task { await store.switchAccount(to: item) }
                                            }
                                        }
                                        .controlSize(.small)
                                        .disabled(store.busyAction != nil)
                                    }
                                }
                                .padding(.horizontal, 10)
                                .padding(.vertical, 6)
                                .background(item.isActive ? Color.accentColor.opacity(0.08) : Color.secondary.opacity(0.06))
                                .clipShape(RoundedRectangle(cornerRadius: 6))
                            }
                        }
                    }
                }

                VStack(alignment: .leading, spacing: 6) {
                    Text("本机账号")
                        .font(.subheadline.weight(.medium))

                    if snap.personalAccounts.isEmpty {
                        Text("暂未检测到本机账号。")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .padding(.vertical, 4)
                    } else {
                        VStack(spacing: 4) {
                            ForEach(snap.personalAccounts) { slot in
                                HStack(spacing: 8) {
                                    Image(systemName: slot.isActiveOnDisk ? "checkmark.circle.fill" : "circle")
                                        .font(.caption)
                                        .foregroundStyle(slot.isActiveOnDisk ? Color.accentColor : Color.secondary)
                                    VStack(alignment: .leading, spacing: 1) {
                                        Text(slot.displayName)
                                            .font(.subheadline)
                                            .lineLimit(1)
                                        if let sub = slot.workspaceSuffix {
                                            Text(sub)
                                                .font(.caption2)
                                                .foregroundStyle(.secondary)
                                        }
                                    }
                                    Spacer()
                                    if !slot.isActiveOnDisk {
                                        Button("切换") {
                                            let target = AccountSwitcherItem(
                                                source: .personal,
                                                targetId: slot.id,
                                                title: slot.displayName,
                                                subtitle: slot.workspaceSuffix,
                                                tag: "本机",
                                                remaining: nil,
                                                isActive: false,
                                                isLease: false
                                            )
                                            if hasActiveLease {
                                                store.settingsUI.pendingLeaseSwitch = target
                                            } else {
                                                Task { await store.switchAccount(to: target) }
                                            }
                                        }
                                        .controlSize(.small)
                                        .disabled(store.busyAction != nil)

                                        Button("移除") {
                                            store.settingsUI.pendingRemoveSlot = slot
                                        }
                                        .controlSize(.small)
                                        .disabled(store.busyAction != nil)
                                    } else {
                                        Text("当前")
                                            .font(.caption)
                                            .foregroundStyle(.secondary)
                                    }
                                }
                                .padding(.horizontal, 10)
                                .padding(.vertical, 6)
                                .background(Color.secondary.opacity(0.06))
                                .clipShape(RoundedRectangle(cornerRadius: 6))
                            }
                        }
                    }
                }

                VStack(alignment: .leading, spacing: 6) {
                    Text("最近记录")
                        .font(.subheadline.weight(.medium))
                    if snap.logs.isEmpty {
                        Text("暂无记录")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else {
                        VStack(alignment: .leading, spacing: 4) {
                            ForEach(snap.logs.prefix(12)) { entry in
                                HStack(alignment: .top, spacing: 10) {
                                    Text(MinimalDisplay.formatTimeShort(iso: entry.at))
                                        .font(.caption.monospacedDigit())
                                        .foregroundStyle(.secondary)
                                        .frame(width: 56, alignment: .leading)
                                    Text(entry.detail)
                                        .font(.caption)
                                        .foregroundStyle(.primary)
                                        .fixedSize(horizontal: false, vertical: true)
                                }
                            }
                        }
                    }
                }
            }
            .padding(18)
        }
    }

    private var statusSummaryLine: String {
        var parts = [MinimalDisplay.statusText(for: snap)]
        if let tenant = snap.config.tenantName, !tenant.isEmpty {
            parts.append(tenant)
        }
        return parts.joined(separator: " · ")
    }

    // MARK: - Tab 2: 环境

    private var environmentTab: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                VStack(alignment: .leading, spacing: 6) {
                    Text("已检测组件")
                        .font(.subheadline.weight(.medium))
                    envRow("Codex CLI", value: snap.appInfo.codexCliVersion.isEmpty ? "未检测到" : snap.appInfo.codexCliVersion)
                    envRow(
                        "桌面端",
                        value: snap.appInfo.desktopAppName.isEmpty
                            ? "未检测到"
                            : "\(snap.appInfo.desktopAppName) \(snap.appInfo.desktopAppVersion)\(snap.desktopRunning ? " · 运行中" : "")"
                    )
                    if let embedded = snap.appInfo.desktopEmbeddedCliVersion, !embedded.isEmpty {
                        envRow("内置 CLI", value: embedded)
                    }
                }

                Divider()

                VStack(alignment: .leading, spacing: 6) {
                    HStack {
                        Text("凭据目录")
                            .font(.subheadline.weight(.medium))
                        Spacer()
                        Button("添加目录…") {
                            addCodexHomeFolder()
                        }
                        .controlSize(.small)
                        .disabled(store.busyAction != nil)
                    }

                    ForEach(snap.homes) { home in
                        HStack(spacing: 8) {
                            VStack(alignment: .leading, spacing: 2) {
                                HStack(spacing: 6) {
                                    Text(home.path)
                                        .font(.caption.monospaced())
                                        .lineLimit(1)
                                        .truncationMode(.middle)
                                    if home.isPrimary {
                                        Text("主目录")
                                            .font(.caption2)
                                            .foregroundStyle(.secondary)
                                    }
                                }
                                Text(homeSubtitle(home))
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                            Spacer()
                            if snap.homes.count > 1 && !(home.isPrimary && hasActiveLease) {
                                Button("移除") {
                                    let next = snap.homes.map(\.path).filter { $0 != home.path }
                                    Task { await store.updateCodexHomes(next) }
                                }
                                .controlSize(.small)
                                .disabled(store.busyAction != nil)
                            }
                        }
                        .padding(.horizontal, 10)
                        .padding(.vertical, 6)
                        .background(Color.secondary.opacity(0.06))
                        .clipShape(RoundedRectangle(cornerRadius: 6))
                    }
                }

                Divider()

                HStack {
                    Text("退出当前托管并恢复本机备份。")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    Spacer()
                    Button("恢复原登录") {
                        store.settingsUI.confirmRestore = true
                    }
                    .controlSize(.small)
                    .disabled(store.busyAction != nil || hasActiveLease)
                }
            }
            .padding(18)
        }
    }

    private func envRow(_ label: String, value: String) -> some View {
        HStack {
            Text(label)
                .font(.caption)
                .foregroundStyle(.secondary)
                .frame(width: 80, alignment: .leading)
            Text(value)
                .font(.caption)
                .foregroundStyle(.primary)
            Spacer()
        }
    }

    private func homeSubtitle(_ home: HomeStatus) -> String {
        var parts: [String] = []
        parts.append(home.markerPhase != nil ? "已托管" : "未托管")
        if home.hasBackup { parts.append("已有备份") }
        return parts.joined(separator: " · ")
    }

    private func addCodexHomeFolder() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.allowsMultipleSelection = false
        panel.prompt = "选择目录"
        if panel.runModal() == .OK, let url = panel.url {
            var list = snap.homes.map(\.path)
            if !list.contains(url.path) {
                list.append(url.path)
                Task { await store.updateCodexHomes(list) }
            }
        }
    }

    // MARK: - Tab 3: 设置

    private var settingsTab: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                VStack(alignment: .leading, spacing: 6) {
                    Text("当前账号")
                        .font(.subheadline.weight(.medium))
                    HStack {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(snap.enrolled ? MinimalDisplay.deviceDisplayName(for: snap) : "未登录")
                                .font(.caption)
                            if let tenant = snap.config.tenantName, !tenant.isEmpty {
                                Text(tenant)
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                        }
                        Spacer()
                        if !snap.enrolled {
                            Button("登录") {
                                openWindow(id: "login")
                                NSApp.activate(ignoringOtherApps: true)
                            }
                            .controlSize(.small)
                        }
                    }
                }

                Divider()

                VStack(alignment: .leading, spacing: 8) {
                    Toggle("开机自启", isOn: Binding(
                        get: { store.launchAtLogin },
                        set: { store.toggleLaunchAtLogin($0) }
                    ))
                    .font(.subheadline)

                    Toggle("授权到期前提醒", isOn: Binding(
                        get: { snap.config.notifyExpiry },
                        set: { val in Task { await store.updatePreferences(notifyExpiry: val) } }
                    ))
                    .font(.subheadline)
                }

                Divider()

                HStack {
                    Button("导出诊断") {
                        Task { await exportDiagnostics() }
                    }
                    .controlSize(.small)

                    Spacer()

                    if snap.enrolled {
                        Button("退出登录", role: .destructive) {
                            store.settingsUI.confirmLogout = true
                        }
                        .controlSize(.small)
                        .disabled(store.busyAction != nil || hasActiveLease)
                    }
                }
                if hasActiveLease {
                    Text("当前存在未归还的 B 模式租约，请先归还后再退出登录。")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                }
            }
            .padding(18)
        }
    }

    private func exportDiagnostics() async {
        guard let text = await store.exportDiagnosticsJSON() else { return }
        let panel = NSSavePanel()
        panel.nameFieldStringValue = "oliver-accts-diagnostics.json"
        panel.allowedContentTypes = [.json]
        if panel.runModal() == .OK, let url = panel.url {
            try? text.write(to: url, atomically: true, encoding: .utf8)
            store.bannerNotice = "诊断文件已保存"
        }
    }
}
