import Foundation
import Testing
@testable import OliverACCTSKit

@Suite("OliverACCTSKit Tests")
struct OliverACCTSKitTests {
    @Test("Decodes full LocalSnapshot JSON with cloud grants, personal slots, and zero token hashes")
    func decodesFullSnapshot() throws {
        let json = """
        {
          "enrolled": true,
          "authMode": "password",
          "connectionState": "online",
          "config": {
            "serverUrl": "https://accts.nevas.dev",
            "deviceName": "Oliver-MBP",
            "username": "oliver",
            "tenantName": "研发组",
            "deviceId": "dev_1",
            "portalUrl": "https://accts.nevas.dev/portal/",
            "notifyExpiry": true,
            "backgroundMode": true
          },
          "identity": {
            "exists": false,
            "expired": false,
            "hasPendingRenew": false,
            "permOk": false
          },
          "grant": {
            "grantId": "grt_1",
            "accountId": "acc_1",
            "mode": "share",
            "generation": 4,
            "email": "cloud1@example.com",
            "planType": "plus",
            "atExpiresAt": "2026-12-21T08:00:00Z",
            "endsAt": "2026-12-25T08:00:00Z",
            "chatgptAccountId": "cg_1",
            "chatgptUserId": "usr_1"
          },
          "cloudGrants": [
            {
              "id": "grt_1",
              "accountId": "acc_1",
              "label": "主力共享",
              "email": "cloud1@example.com",
              "chatgptAccountId": "cg_1",
              "chatgptUserId": "usr_1",
              "planType": "plus",
              "kind": "share",
              "status": "active",
              "generation": 4,
              "atExpiresAt": "2026-12-21T08:00:00Z",
              "startsAt": "2026-12-20T00:00:00Z",
              "endsAt": "2026-12-25T08:00:00Z"
            },
            {
              "id": "grt_2",
              "accountId": "acc_2",
              "label": "备用Team",
              "email": "cloud2@example.com",
              "chatgptAccountId": "cg_2",
              "chatgptUserId": "usr_2",
              "planType": "team",
              "kind": "share",
              "status": "standby",
              "generation": 2,
              "atExpiresAt": "2026-12-21T08:00:00Z",
              "startsAt": "2026-12-20T00:00:00Z",
              "endsAt": "2026-12-24T08:00:00Z"
            }
          ],
          "personalAccounts": [
            {
              "id": "usr_me|account:ws_plus",
              "email": "me@example.com",
              "planType": "plus",
              "chatgptAccountId": "ws_plus",
              "chatgptUserId": "usr_me",
              "updatedAt": "2026-12-20T01:00:00Z",
              "isActiveOnDisk": false
            },
            {
              "id": "usr_me|account:ws_team",
              "email": "me@example.com",
              "planType": "team",
              "chatgptAccountId": "ws_team",
              "chatgptUserId": "usr_me",
              "updatedAt": "2026-12-20T01:05:00Z",
              "isActiveOnDisk": false
            }
          ],
          "activeAccount": {
            "source": "cloud",
            "id": "grt_1"
          },
          "hasPendingUpload": false,
          "offlineWiped": false,
          "personalSwitch": false,
          "hasStash": true,
          "homes": [
            { "path": "/Users/test/.codex", "isPrimary": true, "markerPhase": "managed", "markerGrantId": "grt_1", "hasBackup": true }
          ],
          "appInfo": {
            "codexCliVersion": "0.166.0",
            "desktopAppName": "ChatGPT",
            "desktopAppVersion": "26.1212.42035",
            "desktopBundleId": "com.openai.codex",
            "desktopEmbeddedCliVersion": "0.178.0-alpha.5",
            "desktopAppRunning": true,
            "codexHomes": ["/Users/test/.codex"]
          },
          "desktopRunning": true,
          "desktopHint": false,
          "logs": []
        }
        """

        let snap = try JSONDecoder().decode(LocalSnapshot.self, from: Data(json.utf8))
        #expect(snap.enrolled == true)
        #expect(snap.authMode == "password")
        #expect(snap.config.serverUrl == "https://accts.nevas.dev")
        #expect(snap.cloudGrants.count == 2)
        #expect(snap.personalAccounts.count == 2)
        #expect(MinimalDisplay.deviceDisplayName(for: snap) == "oliver")
        // Snapshots from older helpers carry no access-mode fields.
        #expect(snap.tenantAccessMode == nil)
        #expect(snap.canRequestSwap == nil)
        #expect(snap.pendingSwap == nil)
        #expect(MinimalDisplay.swapControlState(for: snap) == .hidden)

        let now = MinimalDisplay.parseISO8601("2026-12-20T02:00:00Z")!
        let items = MinimalDisplay.switcherItems(for: snap, now: now)
        #expect(items.count == 4)
        #expect(items[0].isActive == true)
        #expect(items[0].tag == "云端")
        #expect(items[1].isActive == false)
        #expect(items[2].source == .personal)
        #expect(items[3].source == .personal)
        #expect(items[2].subtitle != items[3].subtitle)
        #expect(items[2].tag == "本机")

        // Active grant must still appear even if cloudGrants lags behind an active token push.
        var lagged = snap
        lagged.cloudGrants = [snap.cloudGrants[1]]
        let laggedItems = MinimalDisplay.switcherItems(for: lagged, now: now)
        #expect(laggedItems.first?.targetId == "grt_1")
        #expect(laggedItems.first?.isActive == true)
        #expect(laggedItems.first?.tag == "云端")

        // Cloud grant tags never expose the dispatch mode to end users.
        #expect(CloudGrantSummary(id: "g_share", kind: "share").shortTag == "云端")
        #expect(CloudGrantSummary(id: "g_lease", kind: "lease").shortTag == "云端")

        // Offline-wiped state must decode cleanly and display warning status.
        let offlineJSON = json
            .replacingOccurrences(of: "\"connectionState\": \"online\"", with: "\"connectionState\": \"reconnecting\"")
            .replacingOccurrences(of: "\"offlineWiped\": false", with: "\"offlineWiped\": true")
        let offlineSnap = try JSONDecoder().decode(LocalSnapshot.self, from: Data(offlineJSON.utf8))
        #expect(offlineSnap.offlineWiped == true)
        #expect(MinimalDisplay.statusText(for: offlineSnap) == "已暂清")
        #expect(MinimalDisplay.menuBarSymbol(for: offlineSnap) == "exclamationmark.circle")
    }

    @Test("Auto-detected personal login is listed and checked even before cloud login")
    func personalAccountShownWhenUnenrolled() {
        let snap = LocalSnapshot(
            enrolled: false,
            personalAccounts: [
                PersonalSlotMeta(id: "usr_me|account:ws_plus", email: "me@example.com", planType: "plus", chatgptAccountId: "ws_plus", chatgptUserId: "usr_me", isActiveOnDisk: true)
            ],
            activeAccount: ActiveAccountRef(source: "personal", id: "usr_me|account:ws_plus")
        )
        let items = MinimalDisplay.switcherItems(for: snap)
        #expect(items.count == 1)
        #expect(items.first?.source == .personal)
        #expect(items.first?.title == "me@example.com")
        #expect(items.first?.tag == "本机")
        #expect(items.first?.isActive == true)
    }

    @Test("Distinguishes in-flight return vs interrupted return needing retry")
    func returnRetryState() {
        let uploading = LocalSnapshot(
            enrolled: true,
            connectionState: "online",
            grant: GrantSnapshot(grantId: "g1", mode: "lease", returning: true),
            returnStage: "uploading"
        )
        #expect(MinimalDisplay.isReturnInFlight(for: uploading) == true)
        #expect(MinimalDisplay.needsReturnRetry(for: uploading) == false)

        let interrupted = LocalSnapshot(
            enrolled: true,
            connectionState: "online",
            grant: GrantSnapshot(grantId: "g1", mode: "lease", returning: true, returnWiped: true),
            activeAccount: ActiveAccountRef(source: "personal", id: "usr|account:ws"),
            returnStage: "failed"
        )
        #expect(MinimalDisplay.isReturnInFlight(for: interrupted) == false)
        #expect(MinimalDisplay.needsReturnRetry(for: interrupted) == true)
        #expect(MinimalDisplay.statusText(for: interrupted) == "待重试")
    }

    @Test("deviceDisplayName prefers trimmed username for password auth and falls back to deviceName for mTLS")
    func deviceDisplayNamePrefersUsernameOrDeviceName() {
        let pwSnap = LocalSnapshot(
            enrolled: true,
            authMode: "password",
            config: UIConfig(deviceName: "Oliver-MBP", username: "  oliver2  ", tenantName: "Oliver")
        )
        #expect(MinimalDisplay.deviceDisplayName(for: pwSnap) == "oliver2")

        let mtlsSnap = LocalSnapshot(
            enrolled: true,
            authMode: "mtls",
            config: UIConfig(deviceName: "Work-MBP", username: "", tenantName: "Oliver")
        )
        #expect(MinimalDisplay.deviceDisplayName(for: mtlsSnap) == "Work-MBP")

        let blankUserSnap = LocalSnapshot(
            enrolled: true,
            authMode: "mtls",
            config: UIConfig(deviceName: "  Studio-Mac  ", username: "   ", tenantName: "Oliver")
        )
        #expect(MinimalDisplay.deviceDisplayName(for: blankUserSnap) == "Studio-Mac")
    }

    @Test("Minimal plain Chinese status text never leaks internal protocol jargon")
    func plainStatusCopy() {
        let states = ["unenrolled", "disconnected", "connecting", "online", "reconnecting", "cert_expired", "revoked"]
        let forbidden = ["WS", "4002", "4001", "JWT", "marker", "Gen", "mTLS", "return_uploaded"]
        for st in states {
            let snap = LocalSnapshot(enrolled: st != "unenrolled", connectionState: st)
            let text = MinimalDisplay.statusText(for: snap)
            #expect(!text.isEmpty)
            for bad in forbidden {
                #expect(!text.contains(bad))
            }
        }
    }

    @Test("Managed-pool swap fields decode and drive the swap control")
    func decodesSwapState() throws {
        let base = try JSONEncoder().encode(LocalSnapshot(enrolled: true, connectionState: "online"))
        var obj = try #require(JSONSerialization.jsonObject(with: base) as? [String: Any])
        obj["tenantAccessMode"] = "pool_managed"
        obj["canRequestSwap"] = true
        obj["pendingSwap"] = false
        var snap = try JSONDecoder().decode(LocalSnapshot.self, from: JSONSerialization.data(withJSONObject: obj))
        #expect(snap.tenantAccessMode == "pool_managed")
        #expect(MinimalDisplay.swapControlState(for: snap) == .available)
        #expect(MinimalDisplay.swapControlState(for: snap).label == "申请换号")

        snap.pendingSwap = true
        #expect(MinimalDisplay.swapControlState(for: snap) == .pending)
        #expect(MinimalDisplay.swapControlState(for: snap).label == "换号审批中")

        let single = LocalSnapshot(enrolled: true, connectionState: "online", tenantAccessMode: "single", canRequestSwap: false, pendingSwap: false)
        #expect(MinimalDisplay.swapControlState(for: single) == .hidden)
        #expect(MinimalDisplay.swapControlState(for: single).label == nil)

        let loggedOut = LocalSnapshot(enrolled: false, canRequestSwap: true, pendingSwap: true)
        #expect(MinimalDisplay.swapControlState(for: loggedOut) == .hidden)
    }

    @Test("Decodes request_swap IPC result")
    func decodesSwapResult() throws {
        let snapData = try JSONEncoder().encode(LocalSnapshot(enrolled: true, connectionState: "online", tenantAccessMode: "pool_managed", canRequestSwap: true, pendingSwap: true))
        let snapObj = try JSONSerialization.jsonObject(with: snapData)
        let payload: [String: Any] = [
            "status": "pending",
            "autoSwapped": false,
            "message": "已提交换号申请，等待管理员审批",
            "snapshot": snapObj,
        ]
        let res = try JSONDecoder().decode(SwapIPCResult.self, from: JSONSerialization.data(withJSONObject: payload))
        #expect(res.status == "pending")
        #expect(res.autoSwapped == false)
        #expect(res.message == "已提交换号申请，等待管理员审批")
        #expect(res.snapshot.pendingSwap == true)
        #expect(MinimalDisplay.swapControlState(for: res.snapshot) == .pending)
    }

    @Test("Long socket path fallback hashes stateDir to isolate instances")
    func socketFallbackPathUnique() {
        let baseA = "/" + String(repeating: "a", count: 95) + "/dirA"
        let baseB = "/" + String(repeating: "a", count: 95) + "/dirB"
        let sockA = HelperSupervisor.defaultSocketPath(stateDir: baseA)
        let sockB = HelperSupervisor.defaultSocketPath(stateDir: baseB)
        #expect(sockA != sockB)
        #expect(sockA.utf8.count < 104)
        #expect(sockB.utf8.count < 104)
    }

    private func makeTestJWT(email: String, accountId: String, userId: String, plan: String) -> String {
        let header = Data(#"{"alg":"none","typ":"JWT"}"#.utf8).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        let payloadJSON = """
        {"email":"\(email)","exp":1999999999,"https://api.openai.com/auth":{"chatgpt_account_id":"\(accountId)","chatgpt_user_id":"\(userId)","chatgpt_plan_type":"\(plan)"}}
        """
        let payload = Data(payloadJSON.utf8).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        return "\(header).\(payload).sig"
    }

    @Test("Live Unix Domain Socket round-trip, reconnect FD safety & multi-workspace switching against packaged accts-agent")
    func liveHelperRoundTrip() async throws {
        let helperPath = ProcessInfo.processInfo.environment["OLIVER_ACCTS_TEST_HELPER"] ?? ""
        try #require(!helperPath.isEmpty && FileManager.default.isExecutableFile(atPath: helperPath), "Set OLIVER_ACCTS_TEST_HELPER to run live helper integration test")

        let base = URL(fileURLWithPath: "/tmp/accts-swift-ipc-\(UUID().uuidString.prefix(8))")
        let stateDir = base.appendingPathComponent("st").path
        let codexHome = base.appendingPathComponent("cx").path
        let sockPath = base.appendingPathComponent("a.sock").path
        try FileManager.default.createDirectory(atPath: stateDir, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(atPath: codexHome, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: base) }

        let jwtPlus = makeTestJWT(email: "oliver@example.com", accountId: "ws-plus-1", userId: "usr-oliver", plan: "plus")
        let authPlus = #"{"auth_mode":"chatgpt","tokens":{"id_token":"\#(jwtPlus)","access_token":"\#(jwtPlus)","refresh_token":"secret_rt_plus_1","account_id":"ws-plus-1"}}"#
        let authFile = URL(fileURLWithPath: codexHome).appendingPathComponent("auth.json")
        try authPlus.write(to: authFile, atomically: true, encoding: .utf8)

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: helperPath)
        proc.arguments = ["-state-dir", stateDir, "-socket", sockPath, "-codex-home", codexHome, "serve-local"]
        proc.standardOutput = FileHandle.nullDevice
        proc.standardError = FileHandle.nullDevice
        try proc.run()
        defer {
            proc.terminate()
            proc.waitUntilExit()
        }

        let client = AgentIPCClient(socketPath: sockPath)
        var connected = false
        for _ in 0..<40 {
            do {
                try await client.connectAsync()
                connected = true
                break
            } catch {
                try await Task.sleep(nanoseconds: 100_000_000)
            }
        }
        #expect(connected == true)
        defer { client.disconnect() }

        // Exercise rapid disconnect/reconnect to verify zero FD double-close races.
        for _ in 0..<3 {
            client.disconnect()
            try await client.connectAsync()
        }

        let rawSnap1 = try await client.callRaw(method: "get_snapshot")
        let rawStr1 = String(data: rawSnap1, encoding: .utf8) ?? ""
        #expect(!rawStr1.contains("secret_rt_plus_1"))
        #expect(!rawStr1.contains("lastRtHash"))
        let snap1 = try JSONDecoder().decode(LocalSnapshot.self, from: rawSnap1)
        #expect(snap1.enrolled == false)
        #expect(snap1.config.serverUrl == "https://accts.nevas.dev")
        #expect(snap1.personalAccounts.count == 1)
        #expect(snap1.activeAccount.source == "personal")
        #expect(snap1.activeAccount.id == "usr-oliver|account:ws-plus-1")

        let jwtTeam = makeTestJWT(email: "oliver@example.com", accountId: "ws-team-2", userId: "usr-oliver", plan: "team")
        let authTeam = #"{"auth_mode":"chatgpt","tokens":{"id_token":"\#(jwtTeam)","access_token":"\#(jwtTeam)","refresh_token":"secret_rt_team_2","account_id":"ws-team-2"}}"#
        try authTeam.write(to: authFile, atomically: true, encoding: .utf8)
        // The helper detects the new login automatically; no manual capture call exists.
        var detected = false
        for _ in 0..<50 {
            let snap = try await client.getSnapshot()
            if snap.personalAccounts.count == 2 && snap.activeAccount.id == "usr-oliver|account:ws-team-2" {
                detected = true
                break
            }
            try await Task.sleep(nanoseconds: 100_000_000)
        }
        #expect(detected == true)

        struct SwitchReq: Encodable, Sendable { let source: String; let id: String }
        let snap2 = try await client.callSnapshot(
            method: "switch_account",
            params: SwitchReq(source: "personal", id: "usr-oliver|account:ws-plus-1")
        )
        #expect(snap2.personalAccounts.count == 2)
        #expect(snap2.activeAccount.id == "usr-oliver|account:ws-plus-1")
        let diskAfter = try String(contentsOf: authFile, encoding: .utf8)
        #expect(diskAfter.contains("secret_rt_plus_1"))
        #expect(diskAfter.contains("ws-plus-1"))
    }

    @Test("Decodes check_update results leniently and formats update sizes")
    func decodesUpdateCheckResult() throws {
        let json = """
        {
          "available": true,
          "currentVersion": "1.2.0",
          "currentBuild": 120,
          "latestVersion": "1.3.0",
          "latestBuild": 130,
          "publishedAt": "2026-12-20T00:00:00Z",
          "notes": "界面重设计，支持应用内增量更新",
          "isIncremental": true,
          "downloadBytes": 389120,
          "fullDmgBytes": 12687769,
          "unchangedFiles": 5,
          "deltaFiles": 2,
          "fullFiles": 1,
          "canSelfUpdate": true
        }
        """
        let result = try JSONDecoder().decode(UpdateCheckResult.self, from: Data(json.utf8))
        #expect(result.available == true)
        #expect(result.latestVersion == "1.3.0")
        #expect(result.deltaFiles == 2)
        #expect(result.blockReason == nil)
        #expect(MinimalDisplay.updateSizeLabel(result) == "增量 380 KB")
        #expect(MinimalDisplay.formatBytes(result.fullDmgBytes) == "12.1 MB")
        #expect(MinimalDisplay.formatBytes(0) == "0 KB")

        // Older helpers without self-update fields still decode.
        let sparse = try JSONDecoder().decode(UpdateCheckResult.self, from: Data(#"{"available":false}"#.utf8))
        #expect(sparse.canSelfUpdate == false)
        #expect(sparse.latestVersion.isEmpty)

        let blocked = try JSONDecoder().decode(
            UpdateCheckResult.self,
            from: Data(#"{"available":true,"latestVersion":"1.3.0","downloadBytes":12687769,"canSelfUpdate":false,"blockReason":"请先将应用拖入「应用程序」文件夹后再更新"}"#.utf8)
        )
        #expect(blocked.canSelfUpdate == false)
        #expect(blocked.blockReason?.contains("应用程序") == true)
        #expect(MinimalDisplay.updateSizeLabel(blocked) == "全量 12.1 MB")

        let progress = try JSONDecoder().decode(UpdateProgress.self, from: Data(#"{"stage":"verifying","percent":92}"#.utf8))
        #expect(MinimalDisplay.updateStageText(progress) == "校验完整性…")
        #expect(MinimalDisplay.updateStageText(UpdateProgress(stage: "relaunching", percent: 100)) == "正在重启更新…")
    }
}
