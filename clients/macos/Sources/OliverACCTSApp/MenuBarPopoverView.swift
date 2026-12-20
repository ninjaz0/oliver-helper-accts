import AppKit
import OliverACCTSKit
import SwiftUI

struct MenuBarPopoverView: View {
    @Bindable var store: AppStore
    @Environment(\.openWindow) private var openWindow

    private var snap: LocalSnapshot { store.snapshot }
    private var ui: PopoverUIState { store.popoverUI }
    private var items: [AccountSwitcherItem] { MinimalDisplay.switcherItems(for: snap) }

    private var isReturnInFlight: Bool {
        MinimalDisplay.isReturnInFlight(for: snap)
    }

    private var needsReturnRetry: Bool {
        MinimalDisplay.needsReturnRetry(for: snap)
    }

    private var hasActiveLease: Bool {
        snap.grant.mode == "lease" && !snap.grant.grantId.isEmpty && snap.grant.returnWiped != true
    }

    private var hasActiveShare: Bool {
        snap.activeAccount.source == "cloud" && snap.grant.mode == "share" && !snap.grant.grantId.isEmpty
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            headerRow

            accountSection

            if let notice = contextualNotice {
                noticeRow(notice)
            }

            if isReturnInFlight {
                returnProgressRow
            }

            if ui.swapFormOpen && swapState == .available {
                swapForm
            } else if let target = ui.pendingLeaseSwitch {
                inlineConfirmBox(
                    text: "切换前将先归还当前 B 模式租约",
                    confirmLabel: "归还并切换"
                ) {
                    ui.pendingLeaseSwitch = nil
                    Task { await store.switchAccount(to: target) }
                } onCancel: {
                    ui.pendingLeaseSwitch = nil
                }
            } else if ui.confirmReturnLease {
                inlineConfirmBox(
                    text: "归还当前 B 模式租约并恢复原登录？",
                    confirmLabel: "确认归还"
                ) {
                    ui.confirmReturnLease = false
                    Task { await store.voluntaryReturn() }
                } onCancel: {
                    ui.confirmReturnLease = false
                }
            }

            updateBanner

            if let err = store.bannerError, !err.isEmpty {
                NoticeBanner(symbol: "exclamationmark.circle.fill", text: err, tone: .danger)
            } else if let ok = store.bannerNotice, !ok.isEmpty {
                NoticeBanner(symbol: "info.circle.fill", text: ok, tone: .neutral)
            }

            VStack(spacing: 8) {
                actionButtons

                if swapState != .hidden && !needsReturnRetry {
                    swapButton
                }
            }

            footerRow
        }
        .padding(14)
        .frame(width: 320)
        .onAppear {
            // Reflect any personal login detected on disk; never race an in-flight user action.
            guard store.helperReady, store.busyAction == nil else { return }
            Task { await store.refreshSnapshot() }
        }
    }

    // MARK: - Header

    private var headerRow: some View {
        HStack(alignment: .center, spacing: 10) {
            VStack(alignment: .leading, spacing: 2) {
                Text(MinimalDisplay.deviceDisplayName(for: snap))
                    .font(.system(size: 14, weight: .semibold))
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
            StatusPill(text: MinimalDisplay.statusText(for: snap), tone: StatusStyle.tone(for: snap))
        }
        .padding(.horizontal, 2)
    }

    // MARK: - Unified Account Switcher

    @ViewBuilder
    private var accountSection: some View {
        if items.isEmpty {
            HStack(spacing: 8) {
                Image(systemName: snap.enrolled ? "tray" : "person.crop.circle.badge.questionmark")
                    .foregroundStyle(.secondary)
                Text(snap.enrolled ? "暂无可用账号" : "未登录")
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity)
            .padding(.vertical, 16)
            .cardBackground()
        } else if items.count <= 5 {
            accountList
                .cardBackground()
        } else {
            ScrollView {
                accountList
            }
            .frame(height: 220)
            .cardBackground()
        }
    }

    private var accountList: some View {
        VStack(spacing: 2) {
            ForEach(items) { item in
                PopoverAccountRow(
                    item: item,
                    isSwitching: store.switchingTargetId == item.id
                ) {
                    handleAccountTap(item)
                }
                .disabled(store.busyAction != nil || isReturnInFlight || needsReturnRetry)
            }
        }
        .padding(4)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func handleAccountTap(_ item: AccountSwitcherItem) {
        guard !item.isActive else { return }
        ui.confirmReturnLease = false
        if hasActiveLease {
            ui.pendingLeaseSwitch = item
        } else {
            ui.pendingLeaseSwitch = nil
            Task { await store.switchAccount(to: item) }
        }
    }

    // MARK: - Contextual Notices & Return Progress

    private struct Notice {
        let symbol: String
        let text: String
        let tone: Tone
        let dismissible: Bool
    }

    private var contextualNotice: Notice? {
        if needsReturnRetry {
            return Notice(symbol: "exclamationmark.triangle.fill", text: "归还中断，请点击重试完成归还。", tone: .warning, dismissible: false)
        }
        if snap.connectionState == "cert_expired" {
            return Notice(symbol: "exclamationmark.triangle.fill", text: "登录凭证已过期，本地登录未受影响。", tone: .warning, dismissible: false)
        }
        if snap.connectionState == "revoked" {
            return Notice(symbol: "xmark.octagon.fill", text: "登录已失效，已恢复原登录。", tone: .danger, dismissible: false)
        }
        if snap.personalSwitch {
            return Notice(symbol: "pause.circle.fill", text: "检测到账号已切换，已暂停同步。", tone: .warning, dismissible: false)
        }
        if snap.offlineWiped {
            return Notice(symbol: "wifi.slash", text: "已断线，暂清托管登录，重连后自动恢复。", tone: .warning, dismissible: false)
        }
        if snap.desktopHint && snap.desktopRunning {
            return Notice(symbol: "arrow.triangle.2.circlepath", text: "ChatGPT 正在运行，未生效请重启。", tone: .accent, dismissible: true)
        }
        return nil
    }

    private func noticeRow(_ notice: Notice) -> some View {
        NoticeBanner(symbol: notice.symbol, text: notice.text, tone: notice.tone) {
            if notice.dismissible {
                Button("知道了") {
                    Task { await store.dismissDesktopHint() }
                }
                .buttonStyle(SubtleButtonStyle())
            }
        }
    }

    // MARK: - Self-update

    /// Compact cobalt banner shown only while a newer release is available.
    @ViewBuilder
    private var updateBanner: some View {
        if let update = store.updateUI.availableUpdate {
            let updating = store.updateUI.isApplying
            VStack(alignment: .leading, spacing: 6) {
                HStack(alignment: .center, spacing: 8) {
                    Image(systemName: "arrow.down.circle.fill")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(Tone.accent.color)
                    Text("新版本 v\(update.latestVersion) · \(MinimalDisplay.updateSizeLabel(update))")
                        .font(.caption.weight(.medium))
                        .lineLimit(1)
                        .truncationMode(.tail)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if updating {
                        ProgressView()
                            .controlSize(.small)
                    } else if update.canSelfUpdate {
                        Button("更新") {
                            Task { await store.applyUpdate() }
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                        .disabled(store.busyAction != nil || isReturnInFlight)
                    } else {
                        Button("详情") {
                            store.settingsUI.selectedTab = .settings
                            openWindow(id: "settings")
                            NSApp.activate(ignoringOtherApps: true)
                        }
                        .buttonStyle(SubtleButtonStyle())
                    }
                }
                if updating, let progress = store.updateUI.progress {
                    ProgressView(value: min(max(progress.percent, 0), 100), total: 100)
                        .progressViewStyle(.linear)
                        .controlSize(.small)
                    Text(MinimalDisplay.updateStageText(progress))
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                } else if let err = store.updateUI.errorMessage, !err.isEmpty {
                    Text(err)
                        .font(.caption2)
                        .foregroundStyle(Tone.danger.color)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 8)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                RoundedRectangle(cornerRadius: 8, style: .continuous)
                    .fill(Tone.accent.color.opacity(0.10))
            )
            .overlay(
                RoundedRectangle(cornerRadius: 8, style: .continuous)
                    .strokeBorder(Tone.accent.color.opacity(0.22), lineWidth: 0.5)
            )
        }
    }

    private var returnProgressRow: some View {
        let stage = snap.returnStage ?? "uploading"
        return HStack(spacing: 6) {
            stepLabel("上传", active: stage == "uploading", done: stage == "wiping" || stage == "confirming" || stage == "done")
            Image(systemName: "chevron.right")
                .font(.system(size: 8, weight: .semibold))
                .foregroundStyle(.tertiary)
            stepLabel("清理", active: stage == "wiping" || stage == "confirming", done: stage == "done")
            Image(systemName: "chevron.right")
                .font(.system(size: 8, weight: .semibold))
                .foregroundStyle(.tertiary)
            stepLabel("完成", active: stage == "done", done: stage == "done")
            Spacer()
            if stage != "done" {
                ProgressView().controlSize(.small)
            }
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 7)
        .background(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .fill(Color.orange.opacity(0.10))
        )
        .overlay(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .strokeBorder(Color.orange.opacity(0.22), lineWidth: 0.5)
        )
    }

    private func stepLabel(_ text: String, active: Bool, done: Bool) -> some View {
        HStack(spacing: 3) {
            if done {
                Image(systemName: "checkmark.circle.fill")
                    .font(.caption2)
                    .foregroundStyle(.green)
            }
            Text(text)
                .font(.caption.weight(active ? .semibold : .regular))
                .foregroundStyle(done ? Color.green : active ? Color.primary : Color.secondary)
        }
    }

    private func inlineConfirmBox(text: String, confirmLabel: String, onConfirm: @escaping () -> Void, onCancel: @escaping () -> Void) -> some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Image(systemName: "arrow.uturn.backward.circle.fill")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.orange)
                Text(text)
                    .font(.caption)
                    .foregroundStyle(.primary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            HStack(spacing: 8) {
                Spacer()
                Button("取消", action: onCancel)
                    .controlSize(.small)
                Button(confirmLabel, action: onConfirm)
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)
            }
        }
        .padding(10)
        .cardBackground(cornerRadius: 8)
    }

    // MARK: - Managed-pool swap

    private var swapState: SwapControlState { MinimalDisplay.swapControlState(for: snap) }

    @ViewBuilder
    private var swapButton: some View {
        if let label = swapState.label {
            Button {
                ui.pendingLeaseSwitch = nil
                ui.confirmReturnLease = false
                ui.swapReason = ""
                ui.swapFormOpen = true
            } label: {
                Label(label, systemImage: swapState == .pending ? "hourglass" : "arrow.left.arrow.right")
                    .labelStyle(.titleAndIcon)
                    .frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
            .controlSize(.large)
            .disabled(swapState != .available || store.busyAction != nil || isReturnInFlight)
        }
    }

    private var swapForm: some View {
        @Bindable var form = store.popoverUI
        return VStack(alignment: .leading, spacing: 8) {
            Label("申请换号", systemImage: "arrow.left.arrow.right")
                .labelStyle(.titleAndIcon)
                .font(.caption.weight(.semibold))
                .foregroundStyle(.secondary)
            TextField("原因（可选）", text: $form.swapReason)
                .textFieldStyle(.roundedBorder)
                .font(.caption)
            HStack(spacing: 8) {
                if store.busyAction == "swap" {
                    ProgressView().controlSize(.small)
                }
                Spacer()
                Button("取消") { ui.swapFormOpen = false }
                    .controlSize(.small)
                Button("提交") {
                    let reason = ui.swapReason
                    Task {
                        if await store.requestSwap(reason: reason) {
                            ui.swapFormOpen = false
                            ui.swapReason = ""
                        }
                    }
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.small)
                .disabled(store.busyAction != nil)
            }
        }
        .padding(10)
        .cardBackground(cornerRadius: 8)
    }

    // MARK: - Action Buttons (max 2)

    private func actionButton(_ title: String, symbol: String, prominent: Bool = false, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Label(title, systemImage: symbol)
                .labelStyle(.titleAndIcon)
                .frame(maxWidth: .infinity)
        }
        .modifier(ActionButtonStyle(prominent: prominent))
        .controlSize(.large)
    }

    @ViewBuilder
    private var actionButtons: some View {
        if needsReturnRetry {
            actionButton("重试归还", symbol: "arrow.clockwise", prominent: true) {
                Task { await store.voluntaryReturn() }
            }
            .disabled(store.busyAction != nil)
        } else if !snap.enrolled || snap.connectionState == "revoked" || snap.connectionState == "cert_expired" {
            actionButton(snap.enrolled ? "重新登录" : "登录", symbol: "person.crop.circle", prominent: true) {
                openLoginWindow()
            }
            .disabled(!store.helperReady)
        } else if hasActiveLease {
            HStack(spacing: 8) {
                actionButton("同步", symbol: "arrow.triangle.2.circlepath") {
                    Task { await store.pullNow() }
                }
                .disabled(store.busyAction != nil || isReturnInFlight)

                actionButton("归还", symbol: "arrow.uturn.backward", prominent: true) {
                    ui.pendingLeaseSwitch = nil
                    ui.confirmReturnLease = true
                }
                .disabled(store.busyAction != nil || isReturnInFlight)
            }
        } else if hasActiveShare {
            HStack(spacing: 8) {
                actionButton("刷新", symbol: "arrow.clockwise") {
                    Task { await store.pullNow() }
                }
                .disabled(store.busyAction != nil)

                actionButton("退出托管", symbol: "rectangle.portrait.and.arrow.right") {
                    Task { await store.restorePersonal() }
                }
                .disabled(store.busyAction != nil)
            }
        } else {
            actionButton("同步", symbol: "arrow.triangle.2.circlepath") {
                Task { await store.pullNow() }
            }
            .disabled(store.busyAction != nil)
        }
    }

    // MARK: - Footer

    private var footerRow: some View {
        VStack(spacing: 8) {
            Divider()
            HStack(spacing: 2) {
                Button {
                    openWindow(id: "settings")
                    NSApp.activate(ignoringOtherApps: true)
                } label: {
                    Label("设置…", systemImage: "gearshape")
                }
                .buttonStyle(SubtleButtonStyle())

                if let portal = snap.config.portalUrl, !portal.isEmpty, let url = URL(string: portal) {
                    Button("门户 ↗") {
                        NSWorkspace.shared.open(url)
                    }
                    .buttonStyle(SubtleButtonStyle())
                }

                Spacer()

                Button {
                    Task {
                        await store.prepareShutdownAndQuit()
                        NSApp.terminate(nil)
                    }
                } label: {
                    Label("退出", systemImage: "power")
                }
                .buttonStyle(SubtleButtonStyle())
            }
        }
    }

    private func openLoginWindow() {
        openWindow(id: "login")
        NSApp.activate(ignoringOtherApps: true)
    }
}

// MARK: - Account row

/// One switcher row: hover tint, accent selection card, mode capsule and remaining time.
private struct PopoverAccountRow: View {
    let item: AccountSwitcherItem
    let isSwitching: Bool
    let action: () -> Void

    private var isHovered = State(initialValue: false)
    @Environment(\.isEnabled) private var isEnabled

    init(item: AccountSwitcherItem, isSwitching: Bool, action: @escaping () -> Void) {
        self.item = item
        self.isSwitching = isSwitching
        self.action = action
    }

    var body: some View {
        Button(action: action) {
            HStack(spacing: 10) {
                leadingIndicator
                    .frame(width: 16, height: 16)

                VStack(alignment: .leading, spacing: 1) {
                    Text(item.title)
                        .font(.subheadline.weight(item.isActive ? .semibold : .regular))
                        .foregroundStyle(.primary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                    if let sub = item.subtitle, !sub.isEmpty {
                        Text(sub)
                            .font(.caption2)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                }

                Spacer(minLength: 6)

                VStack(alignment: .trailing, spacing: 2) {
                    TagCapsule(text: item.tag, tone: item.tagTone)
                    if let rem = item.remaining {
                        Text(rem)
                            .font(.caption2)
                            .foregroundStyle(.secondary)
                            .monospacedDigit()
                            .lineLimit(1)
                    }
                }
            }
            .padding(.horizontal, 8)
            .padding(.vertical, 6)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .fill(rowFill)
            )
            .overlay(
                RoundedRectangle(cornerRadius: 7, style: .continuous)
                    .strokeBorder(item.isActive ? Color.accentColor.opacity(0.3) : Color.clear, lineWidth: 1)
            )
            .contentShape(RoundedRectangle(cornerRadius: 7, style: .continuous))
        }
        .buttonStyle(.plain)
        .opacity(isEnabled || item.isActive ? 1 : 0.6)
        .onHover { hovering in
            isHovered.wrappedValue = hovering
        }
        .animation(.easeOut(duration: 0.12), value: isHovered.wrappedValue)
    }

    @ViewBuilder
    private var leadingIndicator: some View {
        if isSwitching {
            ProgressView()
                .controlSize(.small)
        } else if item.isActive {
            Image(systemName: "checkmark.circle.fill")
                .font(.system(size: 14))
                .foregroundStyle(Color.accentColor)
        } else {
            Image(systemName: item.source == .personal ? "laptopcomputer" : "person.crop.circle")
                .font(.system(size: 13))
                .foregroundStyle(.tertiary)
        }
    }

    private var rowFill: Color {
        if item.isActive { return Color.accentColor.opacity(0.12) }
        if isHovered.wrappedValue && isEnabled { return Color.primary.opacity(0.06) }
        return Color.clear
    }
}
