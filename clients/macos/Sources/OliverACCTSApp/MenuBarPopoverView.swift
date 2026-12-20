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
        VStack(alignment: .leading, spacing: 10) {
            headerRow

            Divider()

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

            if let err = store.bannerError, !err.isEmpty {
                Text(err)
                    .font(.caption)
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            } else if let ok = store.bannerNotice, !ok.isEmpty {
                Text(ok)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            actionButtons

            if swapState != .hidden && !needsReturnRetry {
                swapButton
            }

            Divider()

            footerRow
        }
        .padding(14)
        .frame(width: 300)
        .onAppear {
            // Reflect any personal login detected on disk; never race an in-flight user action.
            guard store.helperReady, store.busyAction == nil else { return }
            Task { await store.refreshSnapshot() }
        }
    }

    // MARK: - Header

    private var headerRow: some View {
        HStack(spacing: 8) {
            Circle()
                .fill(statusColor)
                .frame(width: 8, height: 8)
            Text(MinimalDisplay.deviceDisplayName(for: snap))
                .font(.headline)
                .lineLimit(1)
            Spacer()
            Text(MinimalDisplay.statusText(for: snap))
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    private var statusColor: Color {
        if !snap.enrolled { return .secondary }
        if isReturnInFlight || needsReturnRetry || snap.personalSwitch || snap.offlineWiped || snap.connectionState == "cert_expired" || snap.connectionState == "reconnecting" {
            return .orange
        }
        if snap.connectionState == "revoked" { return .red }
        if snap.connectionState == "online" { return .green }
        return .secondary
    }

    // MARK: - Unified Account Switcher

    @ViewBuilder
    private var accountSection: some View {
        if items.isEmpty {
            Text(snap.enrolled ? "暂无可用账号" : "未登录")
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 6)
        } else if items.count <= 5 {
            VStack(spacing: 4) {
                ForEach(items) { item in
                    accountRow(item)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        } else {
            ScrollView {
                VStack(spacing: 4) {
                    ForEach(items) { item in
                        accountRow(item)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .frame(height: 220)
        }
    }

    private func accountRow(_ item: AccountSwitcherItem) -> some View {
        Button {
            handleAccountTap(item)
        } label: {
            HStack(spacing: 8) {
                Group {
                    if store.switchingTargetId == item.id {
                        ProgressView()
                            .controlSize(.small)
                    } else if item.isActive {
                        Image(systemName: "checkmark")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(.tint)
                    } else {
                        Color.clear
                    }
                }
                .frame(width: 14, height: 14)

                VStack(alignment: .leading, spacing: 1) {
                    Text(item.title)
                        .font(.subheadline.weight(item.isActive ? .medium : .regular))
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

                VStack(alignment: .trailing, spacing: 1) {
                    Text(item.tag)
                        .font(.caption2.weight(.medium))
                        .padding(.horizontal, 5)
                        .padding(.vertical, 1)
                        .background(tagBackground(for: item))
                        .foregroundStyle(tagForeground(for: item))
                        .clipShape(RoundedRectangle(cornerRadius: 4))
                    if let rem = item.remaining {
                        Text(rem)
                            .font(.caption2)
                            .foregroundStyle(.secondary)
                            .monospacedDigit()
                    }
                }
            }
            .padding(.horizontal, 8)
            .padding(.vertical, 6)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(item.isActive ? Color.accentColor.opacity(0.12) : Color.clear)
            .clipShape(RoundedRectangle(cornerRadius: 6))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(store.busyAction != nil || isReturnInFlight || needsReturnRetry)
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

    private func tagBackground(for item: AccountSwitcherItem) -> Color {
        if item.source == .personal { return Color.secondary.opacity(0.14) }
        return item.isLease ? Color.green.opacity(0.15) : Color.accentColor.opacity(0.14)
    }

    private func tagForeground(for item: AccountSwitcherItem) -> Color {
        if item.source == .personal { return .secondary }
        return item.isLease ? .green : .accentColor
    }

    // MARK: - Contextual Notices & Return Progress

    private struct Notice {
        let text: String
        let dismissible: Bool
    }

    private var contextualNotice: Notice? {
        if needsReturnRetry {
            return Notice(text: "归还中断，请点击重试完成归还。", dismissible: false)
        }
        if snap.connectionState == "cert_expired" {
            return Notice(text: "登录凭证已过期，本地登录未受影响。", dismissible: false)
        }
        if snap.connectionState == "revoked" {
            return Notice(text: "登录已失效，已恢复原登录。", dismissible: false)
        }
        if snap.personalSwitch {
            return Notice(text: "检测到账号已切换，已暂停同步。", dismissible: false)
        }
        if snap.offlineWiped {
            return Notice(text: "已断线，暂清托管登录，重连后自动恢复。", dismissible: false)
        }
        if snap.desktopHint && snap.desktopRunning {
            return Notice(text: "ChatGPT 正在运行，未生效请重启。", dismissible: true)
        }
        return nil
    }

    private func noticeRow(_ notice: Notice) -> some View {
        HStack(spacing: 6) {
            Text(notice.text)
                .font(.caption)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            if notice.dismissible {
                Spacer()
                Button("知道了") {
                    Task { await store.dismissDesktopHint() }
                }
                .buttonStyle(.borderless)
                .font(.caption)
            }
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 6)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.secondary.opacity(0.08))
        .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    private var returnProgressRow: some View {
        let stage = snap.returnStage ?? "uploading"
        return HStack(spacing: 6) {
            stepLabel("上传", active: stage == "uploading", done: stage == "wiping" || stage == "confirming" || stage == "done")
            Text("→").font(.caption2).foregroundStyle(.tertiary)
            stepLabel("清理", active: stage == "wiping" || stage == "confirming", done: stage == "done")
            Text("→").font(.caption2).foregroundStyle(.tertiary)
            stepLabel("完成", active: stage == "done", done: stage == "done")
            Spacer()
            if stage != "done" {
                ProgressView().controlSize(.small)
            }
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 6)
        .background(Color.orange.opacity(0.10))
        .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    private func stepLabel(_ text: String, active: Bool, done: Bool) -> some View {
        Text(text)
            .font(.caption.weight(active ? .semibold : .regular))
            .foregroundStyle(done ? .green : active ? .primary : .secondary)
    }

    private func inlineConfirmBox(text: String, confirmLabel: String, onConfirm: @escaping () -> Void, onCancel: @escaping () -> Void) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(text)
                .font(.caption)
                .foregroundStyle(.primary)
            HStack(spacing: 8) {
                Button("取消", action: onCancel)
                    .controlSize(.small)
                Spacer()
                Button(confirmLabel, action: onConfirm)
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)
            }
        }
        .padding(8)
        .background(Color.secondary.opacity(0.09))
        .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    // MARK: - Managed-pool swap

    private var swapState: SwapControlState { MinimalDisplay.swapControlState(for: snap) }

    @ViewBuilder
    private var swapButton: some View {
        if let label = swapState.label {
            Button(label) {
                ui.pendingLeaseSwitch = nil
                ui.confirmReturnLease = false
                ui.swapReason = ""
                ui.swapFormOpen = true
            }
            .frame(maxWidth: .infinity)
            .disabled(swapState != .available || store.busyAction != nil || isReturnInFlight)
        }
    }

    private var swapForm: some View {
        @Bindable var form = store.popoverUI
        return VStack(alignment: .leading, spacing: 6) {
            TextField("原因（可选）", text: $form.swapReason)
                .textFieldStyle(.roundedBorder)
                .font(.caption)
            HStack(spacing: 8) {
                Button("取消") { ui.swapFormOpen = false }
                    .controlSize(.small)
                Spacer()
                if store.busyAction == "swap" {
                    ProgressView().controlSize(.small)
                }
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
        .padding(8)
        .background(Color.secondary.opacity(0.09))
        .clipShape(RoundedRectangle(cornerRadius: 6))
    }

    // MARK: - Action Buttons (max 2)

    @ViewBuilder
    private var actionButtons: some View {
        if needsReturnRetry {
            Button("重试归还") {
                Task { await store.voluntaryReturn() }
            }
            .buttonStyle(.borderedProminent)
            .frame(maxWidth: .infinity)
            .disabled(store.busyAction != nil)
        } else if !snap.enrolled || snap.connectionState == "revoked" || snap.connectionState == "cert_expired" {
            Button(snap.enrolled ? "重新登录" : "登录") {
                openLoginWindow()
            }
            .buttonStyle(.borderedProminent)
            .frame(maxWidth: .infinity)
            .disabled(!store.helperReady)
        } else if hasActiveLease {
            HStack(spacing: 8) {
                Button("同步") {
                    Task { await store.pullNow() }
                }
                .frame(maxWidth: .infinity)
                .disabled(store.busyAction != nil || isReturnInFlight)

                Button("归还") {
                    ui.pendingLeaseSwitch = nil
                    ui.confirmReturnLease = true
                }
                .buttonStyle(.borderedProminent)
                .frame(maxWidth: .infinity)
                .disabled(store.busyAction != nil || isReturnInFlight)
            }
        } else if hasActiveShare {
            HStack(spacing: 8) {
                Button("刷新") {
                    Task { await store.pullNow() }
                }
                .frame(maxWidth: .infinity)
                .disabled(store.busyAction != nil)

                Button("退出托管") {
                    Task { await store.restorePersonal() }
                }
                .frame(maxWidth: .infinity)
                .disabled(store.busyAction != nil)
            }
        } else {
            Button("同步") {
                Task { await store.pullNow() }
            }
            .frame(maxWidth: .infinity)
            .disabled(store.busyAction != nil)
        }
    }

    // MARK: - Footer

    private var footerRow: some View {
        HStack {
            Button("设置…") {
                openWindow(id: "settings")
                NSApp.activate(ignoringOtherApps: true)
            }
            .buttonStyle(.borderless)
            .font(.caption)

            if let portal = snap.config.portalUrl, !portal.isEmpty, let url = URL(string: portal) {
                Text("·").foregroundStyle(.tertiary)
                Button("门户 ↗") {
                    NSWorkspace.shared.open(url)
                }
                .buttonStyle(.borderless)
                .font(.caption)
            }

            Spacer()

            Button("退出") {
                Task {
                    await store.prepareShutdownAndQuit()
                    NSApp.terminate(nil)
                }
            }
            .buttonStyle(.borderless)
            .font(.caption)
            .foregroundStyle(.secondary)
        }
    }

    private func openLoginWindow() {
        openWindow(id: "login")
        NSApp.activate(ignoringOtherApps: true)
    }
}
