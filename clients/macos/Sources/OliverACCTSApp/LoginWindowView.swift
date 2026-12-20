import AppKit
import OliverACCTSKit
import SwiftUI

struct LoginWindowView: View {
    @Bindable var store: AppStore
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        @Bindable var form = store.loginForm

        VStack(spacing: 18) {
            VStack(spacing: 10) {
                SymbolTile(symbol: "key.fill", size: 40, tone: .accent)
                Text("Oliver ACCTS")
                    .font(.headline)
            }
            .frame(maxWidth: .infinity)

            VStack(alignment: .leading, spacing: 12) {
                VStack(alignment: .leading, spacing: 5) {
                    Text("账号")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(.secondary)
                    TextField("输入账号", text: $form.username)
                        .textFieldStyle(.roundedBorder)
                        .controlSize(.large)
                        .textContentType(.username)
                        .onSubmit { submit() }
                }

                VStack(alignment: .leading, spacing: 5) {
                    Text("密码")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(.secondary)
                    SecureField("输入密码", text: $form.password)
                        .textFieldStyle(.roundedBorder)
                        .controlSize(.large)
                        .textContentType(.password)
                        .onSubmit { submit() }
                }
            }

            if let err = form.localError ?? store.bannerError, !err.isEmpty {
                NoticeBanner(symbol: "exclamationmark.circle.fill", text: err, tone: .danger)
            }

            HStack(spacing: 8) {
                Button {
                    form.localError = nil
                    dismiss()
                } label: {
                    Text("取消")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
                .controlSize(.large)
                .keyboardShortcut(.cancelAction)

                Button {
                    submit()
                } label: {
                    Text(store.busyAction == "login" ? "登录中…" : "登录")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.large)
                .keyboardShortcut(.defaultAction)
                .disabled(store.busyAction != nil || !store.helperReady)
            }
        }
        .padding(.horizontal, 24)
        .padding(.top, 22)
        .padding(.bottom, 20)
        .frame(width: 340)
    }

    private func submit() {
        let form = store.loginForm
        form.localError = nil
        let user = form.username.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !user.isEmpty else {
            form.localError = "请输入账号"
            return
        }
        guard !form.password.isEmpty else {
            form.localError = "请输入密码"
            return
        }
        let pw = form.password
        Task {
            let ok = await store.login(username: user, password: pw)
            if ok {
                form.password = ""
                dismiss()
            }
        }
    }
}
