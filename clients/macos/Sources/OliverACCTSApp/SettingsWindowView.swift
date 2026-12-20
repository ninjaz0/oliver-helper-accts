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
            header(selection: $ui.selectedTab)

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
        .frame(width: 560, height: 440)
        .background(Color(nsColor: .windowBackgroundColor))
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


    // MARK: - Header

    private func header(selection: Binding<SettingsUIState.Tab>) -> some View {
        HStack(spacing: 10) {
            SymbolTile(symbol: "key.fill", size: 24, tone: .accent)
            Text("Oliver ACCTS")
                .font(.headline)
            Spacer(minLength: 12)
            PillTabBar(selection: selection)
        }
        .padding(.horizontal, 18)
        .padding(.vertical, 10)
        .background(Color.primary.opacity(0.025))
    }

    // MARK: - Managed-pool swap

    private var swapState: SwapControlState { MinimalDisplay.swapControlState(for: snap) }

    private var swapForm: some View {
        @Bindable var ui = store.settingsUI
        return HStack(spacing: 8) {
            Image(systemName: "arrow.left.arrow.right")
                .font(.caption.weight(.semibold))
                .foregroundStyle(.secondary)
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
        .padding(10)
    }

    // MARK: - Tab 1: 当前

    private var currentTab: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                heroCard

                if snap.offlineWiped {
                    NoticeBanner(symbol: "wifi.slash", text: "已断线，暂清托管登录，重连后自动恢复。", tone: .warning)
                }

                cloudSection

                personalSection
            }
            .padding(18)
        }
    }

    private var heroCard: some View {
        HStack(spacing: 12) {
            SymbolTile(
                symbol: snap.enrolled ? "person.fill" : "person.crop.circle.badge.questionmark",
                size: 38,
                tone: snap.enrolled ? .accent : .neutral
            )
            VStack(alignment: .leading, spacing: 4) {
                HStack(spacing: 8) {
                    Text(MinimalDisplay.deviceDisplayName(for: snap))
                        .font(.title3.weight(.semibold))
                        .lineLimit(1)
                        .truncationMode(.middle)
                    StatusPill(text: MinimalDisplay.statusText(for: snap), tone: StatusStyle.tone(for: snap))
                }
                if let tenant = snap.config.tenantName, !tenant.isEmpty {
                    Text(tenant)
                        .font(.callout)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
            Spacer(minLength: 8)
            if !snap.enrolled {
                Button {
                    openWindow(id: "login")
                    NSApp.activate(ignoringOtherApps: true)
                } label: {
                    Label("登录", systemImage: "person.crop.circle")
                        .labelStyle(.titleAndIcon)
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.regular)
            } else {
                Button {
                    Task { await store.pullNow() }
                } label: {
                    Label("刷新", systemImage: "arrow.clockwise")
                        .labelStyle(.titleAndIcon)
                }
                .buttonStyle(.bordered)
                .controlSize(.regular)
                .disabled(store.busyAction != nil)
            }
        }
        .padding(14)
        .cardBackground(cornerRadius: 12)
    }

    private var cloudSection: some View {
        SectionCard("云端账号") {
            if let label = swapState.label {
                Button {
                    store.settingsUI.swapReason = ""
                    store.settingsUI.swapFeedback = nil
                    store.settingsUI.swapFormOpen = true
                } label: {
                    Label(label, systemImage: swapState == .pending ? "hourglass" : "arrow.left.arrow.right")
                        .labelStyle(.titleAndIcon)
                }
                .controlSize(.small)
                .disabled(swapState != .available || store.busyAction != nil)
            }
        } content: {
            if store.settingsUI.swapFormOpen && swapState == .available {
                swapForm
                CardDivider(leading: 0)
            } else if let feedback = store.settingsUI.swapFeedback, !feedback.isEmpty {
                Text(feedback)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .padding(.horizontal, 14)
                    .padding(.vertical, 8)
                CardDivider(leading: 0)
            }

            if cloudItems.isEmpty {
                emptyRow(symbol: "cloud", text: snap.enrolled ? "暂无分配的云端账号。" : "登录后自动同步。")
            } else {
                VStack(spacing: 2) {
                    ForEach(cloudItems) { item in
                        cloudRow(item)
                    }
                }
                .padding(4)
            }
        }
    }

    private func cloudRow(_ item: AccountSwitcherItem) -> some View {
        HoverRow(isSelected: item.isActive) {
            HStack(spacing: 10) {
                Image(systemName: item.isActive ? "checkmark.circle.fill" : "circle")
                    .font(.system(size: 14))
                    .foregroundStyle(item.isActive ? Color.accentColor : Color.secondary.opacity(0.6))
                VStack(alignment: .leading, spacing: 2) {
                    HStack(spacing: 6) {
                        Text(item.title)
                            .font(.body.weight(item.isActive ? .semibold : .regular))
                            .lineLimit(1)
                            .truncationMode(.middle)
                        TagCapsule(text: item.tag, tone: item.tagTone)
                    }
                    let meta = [item.subtitle, item.remaining].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · ")
                    if !meta.isEmpty {
                        Text(meta)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .monospacedDigit()
                            .lineLimit(1)
                    }
                }
                Spacer(minLength: 8)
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
        }
    }

    private var personalSection: some View {
        SectionCard("本机账号") {
            if snap.personalAccounts.isEmpty {
                emptyRow(symbol: "laptopcomputer", text: "暂未检测到本机账号。")
            } else {
                VStack(spacing: 2) {
                    ForEach(snap.personalAccounts) { slot in
                        personalRow(slot)
                    }
                }
                .padding(4)
            }
        }
    }

    private func personalRow(_ slot: PersonalSlotMeta) -> some View {
        HoverRow {
            HStack(spacing: 10) {
                SymbolTile(symbol: "laptopcomputer", size: 24, tone: slot.isActiveOnDisk ? .accent : .neutral)
                VStack(alignment: .leading, spacing: 2) {
                    Text(slot.displayName)
                        .font(.body.weight(slot.isActiveOnDisk ? .semibold : .regular))
                        .lineLimit(1)
                        .truncationMode(.middle)
                    if let sub = slot.workspaceSuffix {
                        Text(sub)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                }
                Spacer(minLength: 8)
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
                    TagCapsule(text: "当前", tone: .accent)
                }
            }
        }
    }

    private func emptyRow(symbol: String, text: String) -> some View {
        HStack(spacing: 8) {
            Image(systemName: symbol)
                .foregroundStyle(.tertiary)
            Text(text)
                .font(.callout)
                .foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
    }

    // MARK: - Tab 2: 环境

    private struct EnvItem: Identifiable {
        let id: String
        let symbol: String
        let value: String
    }

    private var envItems: [EnvItem] {
        var list = [
            EnvItem(
                id: "Codex CLI",
                symbol: "terminal",
                value: snap.appInfo.codexCliVersion.isEmpty ? "未检测到" : snap.appInfo.codexCliVersion
            ),
            EnvItem(
                id: "桌面端",
                symbol: "macwindow",
                value: snap.appInfo.desktopAppName.isEmpty
                    ? "未检测到"
                    : "\(snap.appInfo.desktopAppName) \(snap.appInfo.desktopAppVersion)\(snap.desktopRunning ? " · 运行中" : "")"
            ),
        ]
        if let embedded = snap.appInfo.desktopEmbeddedCliVersion, !embedded.isEmpty {
            list.append(EnvItem(id: "内置 CLI", symbol: "cpu", value: embedded))
        }
        return list
    }

    private var environmentTab: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                SectionCard("已检测组件") {
                    ForEach(Array(envItems.enumerated()), id: \.element.id) { index, item in
                        if index > 0 {
                            CardDivider(leading: 46)
                        }
                        envRow(item)
                    }
                }

                SectionCard("凭据目录") {
                    Button {
                        addCodexHomeFolder()
                    } label: {
                        Label("添加目录…", systemImage: "plus")
                            .labelStyle(.titleAndIcon)
                    }
                    .controlSize(.small)
                    .disabled(store.busyAction != nil)
                } content: {
                    if snap.homes.isEmpty {
                        emptyRow(symbol: "folder", text: "暂无凭据目录。")
                    } else {
                        ForEach(Array(snap.homes.enumerated()), id: \.element.id) { index, home in
                            if index > 0 {
                                CardDivider(leading: 46)
                            }
                            homeRow(home)
                        }
                    }
                }

                HStack(spacing: 12) {
                    SymbolTile(symbol: "arrow.uturn.backward", size: 24, tone: .neutral)
                    Text("退出当前托管并恢复本机备份。")
                        .font(.callout)
                        .foregroundStyle(.secondary)
                    Spacer(minLength: 8)
                    Button("恢复原登录") {
                        store.settingsUI.confirmRestore = true
                    }
                    .controlSize(.small)
                    .disabled(store.busyAction != nil || hasActiveLease)
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 10)
                .cardBackground()
            }
            .padding(18)
        }
    }

    private func envRow(_ item: EnvItem) -> some View {
        HStack(spacing: 12) {
            SymbolTile(symbol: item.symbol, size: 24, tone: .neutral)
            Text(item.id)
                .font(.callout)
            Spacer(minLength: 12)
            Text(item.value)
                .font(.callout)
                .foregroundStyle(.secondary)
                .monospacedDigit()
                .lineLimit(1)
                .truncationMode(.middle)
                .textSelection(.enabled)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 9)
    }

    private func homeRow(_ home: HomeStatus) -> some View {
        HStack(spacing: 12) {
            SymbolTile(symbol: home.isPrimary ? "folder.fill" : "folder", size: 24, tone: home.isPrimary ? .accent : .neutral)
            VStack(alignment: .leading, spacing: 4) {
                Text(home.path)
                    .font(.system(.caption, design: .monospaced))
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .help(home.path)
                HStack(spacing: 4) {
                    if home.isPrimary {
                        TagCapsule(text: "主目录", tone: .accent)
                    }
                    TagCapsule(text: home.markerPhase != nil ? "已托管" : "未托管", tone: home.markerPhase != nil ? .success : .neutral)
                    if home.hasBackup {
                        TagCapsule(text: "已有备份", tone: .neutral)
                    }
                }
            }
            Spacer(minLength: 8)
            if snap.homes.count > 1 && !(home.isPrimary && hasActiveLease) {
                Button("移除") {
                    let next = snap.homes.map(\.path).filter { $0 != home.path }
                    Task { await store.updateCodexHomes(next) }
                }
                .controlSize(.small)
                .disabled(store.busyAction != nil)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 9)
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
            VStack(alignment: .leading, spacing: 18) {
                SectionCard("当前账号") {
                    accountSummaryRow
                }

                SectionCard("偏好") {
                    preferenceRow("开机自启", symbol: "power", isOn: Binding(
                        get: { store.launchAtLogin },
                        set: { store.toggleLaunchAtLogin($0) }
                    ))
                    CardDivider(leading: 46)
                    preferenceRow("授权到期前提醒", symbol: "bell", isOn: Binding(
                        get: { snap.config.notifyExpiry },
                        set: { val in Task { await store.updatePreferences(notifyExpiry: val) } }
                    ))
                }

                SectionCard("版本与更新") {
                    versionRow
                    if let update = store.updateUI.availableUpdate {
                        CardDivider(leading: 46)
                        updateDetailRow(update)
                    }
                }

                settingsActionBar
            }
            .padding(18)
        }
    }

    private var accountSummaryRow: some View {
        HStack(spacing: 12) {
            SymbolTile(
                symbol: snap.enrolled ? "person.fill" : "person.crop.circle.badge.questionmark",
                size: 28,
                tone: snap.enrolled ? .accent : .neutral
            )
            VStack(alignment: .leading, spacing: 2) {
                Text(snap.enrolled ? MinimalDisplay.deviceDisplayName(for: snap) : "未登录")
                    .font(.body.weight(.medium))
                    .lineLimit(1)
                    .truncationMode(.middle)
                if let tenant = snap.config.tenantName, !tenant.isEmpty {
                    Text(tenant)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
            Spacer(minLength: 8)
            if !snap.enrolled {
                Button("登录") {
                    openWindow(id: "login")
                    NSApp.activate(ignoringOtherApps: true)
                }
                .controlSize(.small)
            } else {
                StatusPill(text: MinimalDisplay.statusText(for: snap), tone: StatusStyle.tone(for: snap))
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
    }

    private var settingsActionBar: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Button {
                    Task { await exportDiagnostics() }
                } label: {
                    Label("导出诊断", systemImage: "square.and.arrow.up")
                        .labelStyle(.titleAndIcon)
                }
                .controlSize(.regular)

                Spacer()

                if snap.enrolled {
                    Button(role: .destructive) {
                        store.settingsUI.confirmLogout = true
                    } label: {
                        Label("退出登录", systemImage: "rectangle.portrait.and.arrow.right")
                            .labelStyle(.titleAndIcon)
                    }
                    .controlSize(.regular)
                    .disabled(store.busyAction != nil || hasActiveLease)
                }
            }
            if hasActiveLease {
                NoticeBanner(
                    symbol: "info.circle.fill",
                    text: "当前存在未归还的 B 模式租约，请先归还后再退出登录。",
                    tone: .neutral
                )
            }
        }
    }

    // MARK: - 版本与更新

    private var versionRow: some View {
        let updates = store.updateUI
        return HStack(spacing: 12) {
            SymbolTile(symbol: "arrow.triangle.2.circlepath", size: 24, tone: .neutral)
            VStack(alignment: .leading, spacing: 2) {
                Text("当前版本 v\(store.runtime.version)")
                    .font(.callout)
                if let err = updates.errorMessage, !err.isEmpty, !updates.isApplying {
                    Text(err)
                        .font(.caption)
                        .foregroundStyle(Tone.danger.color)
                        .fixedSize(horizontal: false, vertical: true)
                } else if updates.showUpToDate {
                    Label("已是最新版本", systemImage: "checkmark.circle.fill")
                        .labelStyle(.titleAndIcon)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                } else if store.runtime.build > 0 {
                    Text("构建 \(store.runtime.build)")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            Spacer(minLength: 12)
            Button {
                Task { await store.checkForUpdates(manual: true) }
            } label: {
                if updates.isChecking {
                    ProgressView()
                        .controlSize(.small)
                } else {
                    Text("检查更新")
                }
            }
            .controlSize(.small)
            .disabled(updates.isChecking || updates.isApplying || !store.helperReady)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
    }

    private func updateSizePill(_ update: UpdateCheckResult) -> String {
        let full = MinimalDisplay.formatBytes(update.fullDmgBytes > 0 ? update.fullDmgBytes : update.downloadBytes)
        if update.isIncremental {
            return "增量 \(MinimalDisplay.formatBytes(update.downloadBytes)) / 全量 \(full)"
        }
        return "全量 \(full)"
    }

    private func updateDetailRow(_ update: UpdateCheckResult) -> some View {
        let updates = store.updateUI
        return VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .center, spacing: 8) {
                Text("新版本 v\(update.latestVersion)")
                    .font(.callout.weight(.semibold))
                TagCapsule(text: updateSizePill(update), tone: .accent)
                Spacer(minLength: 8)
                if update.canSelfUpdate && !updates.isApplying {
                    Button("立即更新") {
                        Task { await store.applyUpdate() }
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)
                    .disabled(store.busyAction != nil || !store.helperReady)
                }
            }
            if !update.notes.isEmpty {
                Text(update.notes)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(4)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if updates.isApplying {
                VStack(alignment: .leading, spacing: 4) {
                    ProgressView(value: min(max(updates.progress?.percent ?? 0, 0), 100), total: 100)
                        .progressViewStyle(.linear)
                    Text(updates.progress.map { MinimalDisplay.updateStageText($0) } ?? "正在检查更新…")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            } else if !update.canSelfUpdate {
                NoticeBanner(
                    symbol: "info.circle.fill",
                    text: update.blockReason ?? "当前无法应用内更新，请下载安装包更新",
                    tone: .neutral
                ) {
                    if let raw = update.downloadUrl, let url = URL(string: raw) {
                        Button("下载安装包") {
                            NSWorkspace.shared.open(url)
                        }
                        .buttonStyle(SubtleButtonStyle())
                    }
                }
            }
        }
        .padding(.leading, 46)
        .padding(.trailing, 12)
        .padding(.vertical, 10)
    }

    private func preferenceRow(_ title: String, symbol: String, isOn: Binding<Bool>) -> some View {
        HStack(spacing: 12) {
            SymbolTile(symbol: symbol, size: 24, tone: .neutral)
            Text(title)
                .font(.callout)
            Spacer(minLength: 12)
            Toggle(title, isOn: isOn)
                .labelsHidden()
                .toggleStyle(.switch)
                .controlSize(.small)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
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
