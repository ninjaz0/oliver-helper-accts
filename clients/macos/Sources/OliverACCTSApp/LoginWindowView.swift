import AppKit
import OliverACCTSKit
import SwiftUI

struct LoginWindowView: View {
    @Bindable var store: AppStore
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        @Bindable var form = store.loginForm

        VStack(alignment: .leading, spacing: 14) {
            Text("登录")
                .font(.headline)

            Grid(alignment: .leading, horizontalSpacing: 10, verticalSpacing: 10) {
                GridRow {
                    Text("账号")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField("输入账号", text: $form.username)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit { submit() }
                }

                GridRow {
                    Text("密码")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    SecureField("输入密码", text: $form.password)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit { submit() }
                }
            }

            if let err = form.localError ?? store.bannerError, !err.isEmpty {
                Text(err)
                    .font(.caption)
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 2)

            HStack {
                Button("取消") {
                    form.localError = nil
                    dismiss()
                }
                Spacer()
                Button(store.busyAction == "login" ? "登录中…" : "登录") {
                    submit()
                }
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.defaultAction)
                .disabled(store.busyAction != nil || !store.helperReady)
            }
        }
        .padding(18)
        .frame(width: 320)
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
