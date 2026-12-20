import Foundation

public struct UIConfig: Codable, Equatable, Sendable {
    public var serverUrl: String
    public var caPath: String?
    public var deviceName: String?
    public var username: String?
    public var tenantName: String?
    public var deviceId: String?
    public var portalUrl: String?
    public var codexHomes: [String]?
    public var insecureLocal: Bool?
    public var notifyExpiry: Bool
    public var backgroundMode: Bool

    public init(
        serverUrl: String = "https://accts.nevas.dev",
        caPath: String? = nil,
        deviceName: String? = nil,
        username: String? = nil,
        tenantName: String? = nil,
        deviceId: String? = nil,
        portalUrl: String? = nil,
        codexHomes: [String]? = nil,
        insecureLocal: Bool? = nil,
        notifyExpiry: Bool = true,
        backgroundMode: Bool = true
    ) {
        self.serverUrl = serverUrl
        self.caPath = caPath
        self.deviceName = deviceName
        self.username = username
        self.tenantName = tenantName
        self.deviceId = deviceId
        self.portalUrl = portalUrl
        self.codexHomes = codexHomes
        self.insecureLocal = insecureLocal
        self.notifyExpiry = notifyExpiry
        self.backgroundMode = backgroundMode
    }
}

public struct IdentityInfo: Codable, Equatable, Sendable {
    public var exists: Bool
    public var fingerprint: String?
    public var notBefore: String?
    public var notAfter: String?
    public var daysRemaining: Int?
    public var expired: Bool?
    public var hasPendingRenew: Bool?
    public var permOk: Bool?
    public var error: String?

    public init(
        exists: Bool = false,
        fingerprint: String? = nil,
        notBefore: String? = nil,
        notAfter: String? = nil,
        daysRemaining: Int? = nil,
        expired: Bool? = nil,
        hasPendingRenew: Bool? = nil,
        permOk: Bool? = nil,
        error: String? = nil
    ) {
        self.exists = exists
        self.fingerprint = fingerprint
        self.notBefore = notBefore
        self.notAfter = notAfter
        self.daysRemaining = daysRemaining
        self.expired = expired
        self.hasPendingRenew = hasPendingRenew
        self.permOk = permOk
        self.error = error
    }
}

public struct GrantSnapshot: Codable, Equatable, Sendable {
    public var grantId: String
    public var accountId: String
    public var mode: String
    public var generation: Int64
    public var email: String
    public var planType: String
    public var atExpiresAt: String
    public var endsAt: String
    public var chatgptAccountId: String
    public var chatgptUserId: String
    public var pausedCloud: Bool?
    public var offlineWiped: Bool?
    public var returning: Bool?
    public var returnWiped: Bool?
    public var restoredBackup: Bool?

    public init(
        grantId: String = "",
        accountId: String = "",
        mode: String = "",
        generation: Int64 = 0,
        email: String = "",
        planType: String = "",
        atExpiresAt: String = "",
        endsAt: String = "",
        chatgptAccountId: String = "",
        chatgptUserId: String = "",
        pausedCloud: Bool? = nil,
        offlineWiped: Bool? = nil,
        returning: Bool? = nil,
        returnWiped: Bool? = nil,
        restoredBackup: Bool? = nil
    ) {
        self.grantId = grantId
        self.accountId = accountId
        self.mode = mode
        self.generation = generation
        self.email = email
        self.planType = planType
        self.atExpiresAt = atExpiresAt
        self.endsAt = endsAt
        self.chatgptAccountId = chatgptAccountId
        self.chatgptUserId = chatgptUserId
        self.pausedCloud = pausedCloud
        self.offlineWiped = offlineWiped
        self.returning = returning
        self.returnWiped = returnWiped
        self.restoredBackup = restoredBackup
    }
}

public struct CloudGrantSummary: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var accountId: String
    public var label: String
    public var email: String
    public var chatgptAccountId: String
    public var chatgptUserId: String
    public var planType: String
    public var kind: String      // share | lease
    public var status: String    // active | standby | returning
    public var generation: Int64
    public var atExpiresAt: String
    public var startsAt: String
    public var endsAt: String

    public init(
        id: String,
        accountId: String = "",
        label: String = "",
        email: String = "",
        chatgptAccountId: String = "",
        chatgptUserId: String = "",
        planType: String = "",
        kind: String = "share",
        status: String = "standby",
        generation: Int64 = 1,
        atExpiresAt: String = "",
        startsAt: String = "",
        endsAt: String = ""
    ) {
        self.id = id
        self.accountId = accountId
        self.label = label
        self.email = email
        self.chatgptAccountId = chatgptAccountId
        self.chatgptUserId = chatgptUserId
        self.planType = planType
        self.kind = kind
        self.status = status
        self.generation = generation
        self.atExpiresAt = atExpiresAt
        self.startsAt = startsAt
        self.endsAt = endsAt
    }

    public var displayName: String {
        if !email.isEmpty { return email }
        if !label.isEmpty { return label }
        return "云端账号"
    }

    public var shortTag: String {
        // Dispatch mode is never surfaced to end users; lease handling stays keyed on `kind`.
        "云端"
    }
}

public struct PersonalSlotMeta: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var email: String
    public var planType: String
    public var chatgptAccountId: String
    public var chatgptUserId: String
    public var updatedAt: String
    public var isActiveOnDisk: Bool

    public init(
        id: String,
        email: String = "",
        planType: String = "",
        chatgptAccountId: String = "",
        chatgptUserId: String = "",
        updatedAt: String = "",
        isActiveOnDisk: Bool = false
    ) {
        self.id = id
        self.email = email
        self.planType = planType
        self.chatgptAccountId = chatgptAccountId
        self.chatgptUserId = chatgptUserId
        self.updatedAt = updatedAt
        self.isActiveOnDisk = isActiveOnDisk
    }

    public var displayName: String {
        if !email.isEmpty { return email }
        if !chatgptAccountId.isEmpty {
            let suffix = String(chatgptAccountId.prefix(8))
            return "本机账号 (\(suffix))"
        }
        return "本机账号"
    }

    public var workspaceSuffix: String? {
        guard !planType.isEmpty else { return nil }
        return planType.capitalized
    }
}

public struct ActiveAccountRef: Codable, Equatable, Sendable {
    public var source: String // cloud | personal | none
    public var id: String?

    public init(source: String = "none", id: String? = nil) {
        self.source = source
        self.id = id
    }
}

public struct HomeStatus: Codable, Equatable, Identifiable, Sendable {
    public var path: String
    public var isPrimary: Bool
    public var markerPhase: String?
    public var markerGrantId: String?
    public var hasBackup: Bool

    public var id: String { path }

    public init(
        path: String,
        isPrimary: Bool = false,
        markerPhase: String? = nil,
        markerGrantId: String? = nil,
        hasBackup: Bool = false
    ) {
        self.path = path
        self.isPrimary = isPrimary
        self.markerPhase = markerPhase
        self.markerGrantId = markerGrantId
        self.hasBackup = hasBackup
    }
}

public struct AppInfo: Codable, Equatable, Sendable {
    public var codexCliVersion: String
    public var desktopAppName: String
    public var desktopAppVersion: String
    public var desktopBundleId: String
    public var desktopEmbeddedCliVersion: String?
    public var desktopAppRunning: Bool?
    public var codexHomes: [String]

    public init(
        codexCliVersion: String = "",
        desktopAppName: String = "",
        desktopAppVersion: String = "",
        desktopBundleId: String = "",
        desktopEmbeddedCliVersion: String? = nil,
        desktopAppRunning: Bool? = nil,
        codexHomes: [String] = []
    ) {
        self.codexCliVersion = codexCliVersion
        self.desktopAppName = desktopAppName
        self.desktopAppVersion = desktopAppVersion
        self.desktopBundleId = desktopBundleId
        self.desktopEmbeddedCliVersion = desktopEmbeddedCliVersion
        self.desktopAppRunning = desktopAppRunning
        self.codexHomes = codexHomes
    }
}

public struct LocalLogEntry: Codable, Equatable, Identifiable, Sendable {
    public var at: String
    public var kind: String
    public var detail: String

    public var id: String { "\(at)-\(kind)-\(detail)" }

    public init(at: String, kind: String, detail: String) {
        self.at = at
        self.kind = kind
        self.detail = detail
    }
}

public struct LocalSnapshot: Codable, Equatable, Sendable {
    public var enrolled: Bool
    public var authMode: String
    public var connectionState: String
    public var lastError: String?
    public var config: UIConfig
    public var identity: IdentityInfo
    public var grant: GrantSnapshot
    public var cloudGrants: [CloudGrantSummary]
    public var personalAccounts: [PersonalSlotMeta]
    public var activeAccount: ActiveAccountRef
    public var hasPendingUpload: Bool
    public var offlineWiped: Bool
    public var personalSwitch: Bool
    public var hasStash: Bool
    public var returnStage: String?
    public var homes: [HomeStatus]
    public var appInfo: AppInfo
    public var desktopRunning: Bool
    public var desktopHint: Bool
    public var logs: [LocalLogEntry]
    // Optional so snapshots from older helpers still decode.
    public var tenantAccessMode: String?
    public var canRequestSwap: Bool?
    public var pendingSwap: Bool?

    public init(
        enrolled: Bool = false,
        authMode: String = "",
        connectionState: String = "unenrolled",
        lastError: String? = nil,
        config: UIConfig = UIConfig(),
        identity: IdentityInfo = IdentityInfo(),
        grant: GrantSnapshot = GrantSnapshot(),
        cloudGrants: [CloudGrantSummary] = [],
        personalAccounts: [PersonalSlotMeta] = [],
        activeAccount: ActiveAccountRef = ActiveAccountRef(),
        hasPendingUpload: Bool = false,
        offlineWiped: Bool = false,
        personalSwitch: Bool = false,
        hasStash: Bool = false,
        returnStage: String? = nil,
        homes: [HomeStatus] = [],
        appInfo: AppInfo = AppInfo(),
        desktopRunning: Bool = false,
        desktopHint: Bool = false,
        logs: [LocalLogEntry] = [],
        tenantAccessMode: String? = nil,
        canRequestSwap: Bool? = nil,
        pendingSwap: Bool? = nil
    ) {
        self.enrolled = enrolled
        self.authMode = authMode
        self.connectionState = connectionState
        self.lastError = lastError
        self.config = config
        self.identity = identity
        self.grant = grant
        self.cloudGrants = cloudGrants
        self.personalAccounts = personalAccounts
        self.activeAccount = activeAccount
        self.hasPendingUpload = hasPendingUpload
        self.offlineWiped = offlineWiped
        self.personalSwitch = personalSwitch
        self.hasStash = hasStash
        self.returnStage = returnStage
        self.homes = homes
        self.appInfo = appInfo
        self.desktopRunning = desktopRunning
        self.desktopHint = desktopHint
        self.logs = logs
        self.tenantAccessMode = tenantAccessMode
        self.canRequestSwap = canRequestSwap
        self.pendingSwap = pendingSwap
    }
}

/// Result of the `request_swap` IPC call.
public struct SwapIPCResult: Decodable, Sendable {
    public var status: String
    public var autoSwapped: Bool
    public var message: String
    public var snapshot: LocalSnapshot
}

// MARK: - Self-update

/// Result of the `check_update` IPC call. Every field decodes leniently so
/// older or newer helpers never break the UI.
public struct UpdateCheckResult: Codable, Equatable, Sendable {
    public var available: Bool
    public var currentVersion: String
    public var currentBuild: Int
    public var latestVersion: String
    public var latestBuild: Int
    public var publishedAt: String
    public var notes: String
    public var isIncremental: Bool
    public var downloadBytes: Int64
    public var fullDmgBytes: Int64
    public var unchangedFiles: Int
    public var deltaFiles: Int
    public var fullFiles: Int
    public var canSelfUpdate: Bool
    public var blockReason: String?
    public var downloadUrl: String?

    public init(
        available: Bool = false,
        currentVersion: String = "",
        currentBuild: Int = 0,
        latestVersion: String = "",
        latestBuild: Int = 0,
        publishedAt: String = "",
        notes: String = "",
        isIncremental: Bool = false,
        downloadBytes: Int64 = 0,
        fullDmgBytes: Int64 = 0,
        unchangedFiles: Int = 0,
        deltaFiles: Int = 0,
        fullFiles: Int = 0,
        canSelfUpdate: Bool = false,
        blockReason: String? = nil,
        downloadUrl: String? = nil
    ) {
        self.available = available
        self.currentVersion = currentVersion
        self.currentBuild = currentBuild
        self.latestVersion = latestVersion
        self.latestBuild = latestBuild
        self.publishedAt = publishedAt
        self.notes = notes
        self.isIncremental = isIncremental
        self.downloadBytes = downloadBytes
        self.fullDmgBytes = fullDmgBytes
        self.unchangedFiles = unchangedFiles
        self.deltaFiles = deltaFiles
        self.fullFiles = fullFiles
        self.canSelfUpdate = canSelfUpdate
        self.blockReason = blockReason
        self.downloadUrl = downloadUrl
    }

    private enum CodingKeys: String, CodingKey {
        case available, currentVersion, currentBuild, latestVersion, latestBuild, publishedAt, notes
        case isIncremental, downloadBytes, fullDmgBytes, unchangedFiles, deltaFiles, fullFiles
        case canSelfUpdate, blockReason, downloadUrl
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        available = try c.decodeIfPresent(Bool.self, forKey: .available) ?? false
        currentVersion = try c.decodeIfPresent(String.self, forKey: .currentVersion) ?? ""
        currentBuild = try c.decodeIfPresent(Int.self, forKey: .currentBuild) ?? 0
        latestVersion = try c.decodeIfPresent(String.self, forKey: .latestVersion) ?? ""
        latestBuild = try c.decodeIfPresent(Int.self, forKey: .latestBuild) ?? 0
        publishedAt = try c.decodeIfPresent(String.self, forKey: .publishedAt) ?? ""
        notes = try c.decodeIfPresent(String.self, forKey: .notes) ?? ""
        isIncremental = try c.decodeIfPresent(Bool.self, forKey: .isIncremental) ?? false
        downloadBytes = try c.decodeIfPresent(Int64.self, forKey: .downloadBytes) ?? 0
        fullDmgBytes = try c.decodeIfPresent(Int64.self, forKey: .fullDmgBytes) ?? 0
        unchangedFiles = try c.decodeIfPresent(Int.self, forKey: .unchangedFiles) ?? 0
        deltaFiles = try c.decodeIfPresent(Int.self, forKey: .deltaFiles) ?? 0
        fullFiles = try c.decodeIfPresent(Int.self, forKey: .fullFiles) ?? 0
        canSelfUpdate = try c.decodeIfPresent(Bool.self, forKey: .canSelfUpdate) ?? false
        blockReason = try c.decodeIfPresent(String.self, forKey: .blockReason)
        downloadUrl = try c.decodeIfPresent(String.self, forKey: .downloadUrl)
    }
}

/// `update_progress` IPC push event.
public struct UpdateProgress: Codable, Equatable, Sendable {
    public var stage: String   // checking | downloading | verifying | installing | relaunching | failed
    public var percent: Double // 0...100
    public var detail: String

    public init(stage: String, percent: Double = 0, detail: String = "") {
        self.stage = stage
        self.percent = percent
        self.detail = detail
    }

    private enum CodingKeys: String, CodingKey { case stage, percent, detail }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        stage = try c.decodeIfPresent(String.self, forKey: .stage) ?? ""
        percent = try c.decodeIfPresent(Double.self, forKey: .percent) ?? 0
        detail = try c.decodeIfPresent(String.self, forKey: .detail) ?? ""
    }
}

/// Result of the `apply_update` IPC call.
public struct ApplyUpdateResult: Decodable, Sendable {
    public var ok: Bool
    public var relaunching: Bool
    public var version: String?
}

/// Identity of the running app used for self-update requests.
public struct AppRuntimeInfo: Equatable, Sendable {
    /// Absolute path of the running `.app` bundle; "" when not launched from a bundle.
    public let bundlePath: String
    public let version: String
    public let build: Int
    public let pid: Int32

    public init(bundlePath: String, version: String, build: Int, pid: Int32) {
        self.bundlePath = bundlePath
        self.version = version
        self.build = build
        self.pid = pid
    }

    public static func current() -> AppRuntimeInfo {
        let bundle = Bundle.main
        let info = bundle.infoDictionary ?? [:]
        let version = (info["CFBundleShortVersionString"] as? String) ?? "0.0.0"
        let build = Int((info["CFBundleVersion"] as? String) ?? "") ?? 0
        let isApp = bundle.bundleURL.pathExtension == "app"
        return AppRuntimeInfo(
            bundlePath: isApp ? bundle.bundlePath : "",
            version: version,
            build: build,
            pid: ProcessInfo.processInfo.processIdentifier
        )
    }
}

/// What the managed-pool swap control should show.
public enum SwapControlState: Equatable, Sendable {
    case hidden
    case available
    case pending

    public var label: String? {
        switch self {
        case .hidden: return nil
        case .available: return "申请换号"
        case .pending: return "换号审批中"
        }
    }
}

public struct AccountSwitcherItem: Identifiable, Equatable, Sendable {
    public enum Source: String, Sendable {
        case cloud
        case personal
    }

    public let source: Source
    public let targetId: String
    public let title: String
    public let subtitle: String?
    public let tag: String        // 云端 | 本机
    public let remaining: String? // e.g. "剩 5 小时"
    public let isActive: Bool
    public let isLease: Bool

    public var id: String { "\(source.rawValue):\(targetId)" }

    public init(
        source: Source,
        targetId: String,
        title: String,
        subtitle: String?,
        tag: String,
        remaining: String?,
        isActive: Bool,
        isLease: Bool
    ) {
        self.source = source
        self.targetId = targetId
        self.title = title
        self.subtitle = subtitle
        self.tag = tag
        self.remaining = remaining
        self.isActive = isActive
        self.isLease = isLease
    }
}

/// Concise, plain-language presentation helpers (zero internal protocol jargon).
public enum MinimalDisplay {
    public static func swapControlState(for snapshot: LocalSnapshot) -> SwapControlState {
        guard snapshot.enrolled, snapshot.tenantAccessMode == "pool_managed" else { return .hidden }
        if snapshot.pendingSwap == true { return .pending }
        if snapshot.canRequestSwap == true { return .available }
        return .hidden
    }

    public static func isReturnInFlight(for snapshot: LocalSnapshot) -> Bool {
        snapshot.returnStage == "uploading" || snapshot.returnStage == "wiping" || snapshot.returnStage == "confirming"
    }

    public static func needsReturnRetry(for snapshot: LocalSnapshot) -> Bool {
        if isReturnInFlight(for: snapshot) { return false }
        return snapshot.returnStage == "failed" || (snapshot.grant.mode == "lease" && snapshot.grant.returning == true)
    }

    public static func statusText(for snapshot: LocalSnapshot, now: Date = Date()) -> String {
        if !snapshot.enrolled {
            return "未登录"
        }
        if isReturnInFlight(for: snapshot) {
            return "归还中"
        }
        if needsReturnRetry(for: snapshot) {
            return "待重试"
        }
        if snapshot.personalSwitch {
            return "已暂停"
        }
        if snapshot.offlineWiped && snapshot.connectionState != "online" {
            return "已暂清"
        }
        switch snapshot.connectionState {
        case "online":
            return "在线"
        case "connecting":
            return "连接中"
        case "reconnecting":
            return "重连中"
        case "cert_expired":
            return "凭证过期"
        case "revoked":
            return "已失效"
        case "disconnected":
            return "离线"
        default:
            return "未登录"
        }
    }

    public static func menuBarSymbol(for snapshot: LocalSnapshot) -> String {
        if !snapshot.enrolled {
            return "key"
        }
        if isReturnInFlight(for: snapshot) {
            return "arrow.triangle.2.circlepath"
        }
        if needsReturnRetry(for: snapshot) || snapshot.personalSwitch || snapshot.offlineWiped || snapshot.connectionState == "cert_expired" {
            return "exclamationmark.circle"
        }
        if snapshot.connectionState == "revoked" {
            return "xmark.circle"
        }
        if snapshot.connectionState == "online" {
            return "key.fill"
        }
        return "key"
    }

    public static func deviceDisplayName(for snapshot: LocalSnapshot) -> String {
        if let u = snapshot.config.username?.trimmingCharacters(in: .whitespacesAndNewlines), !u.isEmpty {
            return u
        }
        let name = (snapshot.config.deviceName ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if !name.isEmpty { return name }
        return Host.current().localizedName ?? "本机"
    }

    public static func switcherItems(for snapshot: LocalSnapshot, now: Date = Date()) -> [AccountSwitcherItem] {
        var items: [AccountSwitcherItem] = []

        var cloudList = snapshot.cloudGrants
        if !snapshot.grant.grantId.isEmpty && !cloudList.contains(where: { $0.id == snapshot.grant.grantId }) {
            cloudList.insert(CloudGrantSummary(
                id: snapshot.grant.grantId,
                accountId: snapshot.grant.accountId,
                label: snapshot.grant.email,
                email: snapshot.grant.email,
                chatgptAccountId: snapshot.grant.chatgptAccountId,
                chatgptUserId: snapshot.grant.chatgptUserId,
                planType: snapshot.grant.planType,
                kind: snapshot.grant.mode,
                status: snapshot.grant.returning == true ? "returning" : "active",
                generation: snapshot.grant.generation,
                atExpiresAt: snapshot.grant.atExpiresAt,
                startsAt: "",
                endsAt: snapshot.grant.endsAt
            ), at: 0)
        }

        for g in cloudList {
            let active = snapshot.activeAccount.source == "cloud" && snapshot.activeAccount.id == g.id
            let sub: String? = {
                if !g.label.isEmpty && !g.email.isEmpty && g.label != g.email {
                    return g.label
                }
                return g.planType.isEmpty ? nil : g.planType.capitalized
            }()
            items.append(AccountSwitcherItem(
                source: .cloud,
                targetId: g.id,
                title: g.displayName,
                subtitle: sub,
                tag: g.shortTag,
                remaining: formatRemaining(iso: g.endsAt, now: now),
                isActive: active,
                isLease: g.kind == "lease"
            ))
        }

        var emailCounts: [String: Int] = [:]
        for p in snapshot.personalAccounts where !p.email.isEmpty {
            emailCounts[p.email, default: 0] += 1
        }
        for p in snapshot.personalAccounts {
            let active = (snapshot.activeAccount.source == "personal" && snapshot.activeAccount.id == p.id) || p.isActiveOnDisk
            let duplicateEmail = !p.email.isEmpty && (emailCounts[p.email] ?? 0) > 1
            let sub: String? = {
                if duplicateEmail {
                    let plan = p.planType.isEmpty ? "" : p.planType.capitalized
                    let acct = p.chatgptAccountId.isEmpty ? "" : String(p.chatgptAccountId.prefix(8))
                    let joined = [plan, acct].filter { !$0.isEmpty }.joined(separator: " · ")
                    return joined.isEmpty ? nil : joined
                }
                return p.workspaceSuffix
            }()
            items.append(AccountSwitcherItem(
                source: .personal,
                targetId: p.id,
                title: p.displayName,
                subtitle: sub,
                tag: "本机",
                remaining: nil,
                isActive: active,
                isLease: false
            ))
        }

        return items
    }

    public static func formatRemaining(iso: String?, now: Date = Date()) -> String? {
        guard let iso, !iso.isEmpty, let target = parseISO8601(iso) else { return nil }
        let sec = Int(target.timeIntervalSince(now))
        if sec <= 0 { return "已过期" }
        if sec < 60 { return "不足 1 分钟" }
        let min = sec / 60
        if min < 60 { return "剩 \(min) 分钟" }
        let hr = min / 60
        let remMin = min % 60
        if hr < 48 {
            return remMin > 0 ? "剩 \(hr) 小时 \(remMin) 分" : "剩 \(hr) 小时"
        }
        let days = hr / 24
        return "剩 \(days) 天"
    }

    public static func formatTimeShort(iso: String?) -> String {
        guard let iso, !iso.isEmpty, let date = parseISO8601(iso) else { return "—" }
        let fmt = DateFormatter()
        fmt.dateFormat = "HH:mm:ss"
        return fmt.string(from: date)
    }

    public static func parseISO8601(_ raw: String) -> Date? {
        let f1 = ISO8601DateFormatter()
        f1.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f1.date(from: raw) { return d }
        let f2 = ISO8601DateFormatter()
        f2.formatOptions = [.withInternetDateTime]
        return f2.date(from: raw)
    }

    /// Compact byte size, e.g. "380 KB" / "12.1 MB".
    public static func formatBytes(_ bytes: Int64) -> String {
        guard bytes > 0 else { return "0 KB" }
        let kb = Double(bytes) / 1024
        if kb < 1024 {
            return "\(max(1, Int(kb.rounded()))) KB"
        }
        let mb = kb / 1024
        if mb < 1024 {
            return mb >= 100 ? "\(Int(mb.rounded())) MB" : String(format: "%.1f MB", mb)
        }
        return String(format: "%.1f GB", mb / 1024)
    }

    /// "增量 380 KB" or "全量 12.1 MB" for an available update.
    public static func updateSizeLabel(_ result: UpdateCheckResult) -> String {
        let size = formatBytes(result.downloadBytes)
        return result.isIncremental ? "增量 \(size)" : "全量 \(size)"
    }

    /// One-line status for an in-flight update.
    public static func updateStageText(_ progress: UpdateProgress) -> String {
        switch progress.stage {
        case "checking": return "正在检查更新…"
        case "downloading": return progress.detail.isEmpty ? "下载更新文件…" : progress.detail
        case "verifying": return "校验完整性…"
        case "installing": return "正在准备重启…"
        case "relaunching": return "正在重启更新…"
        case "failed": return progress.detail.isEmpty ? "更新失败" : progress.detail
        default: return progress.detail
        }
    }

    public static func validateServerURL(_ raw: String, allowInsecureLoopback: Bool) -> String? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return "请输入服务端地址" }
        guard let url = URL(string: trimmed), let scheme = url.scheme?.lowercased(), let host = url.host?.lowercased(), !host.isEmpty else {
            return "服务端地址格式无效"
        }
        if scheme == "https" {
            return nil
        }
        if scheme == "http" && allowInsecureLoopback && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
            return nil
        }
        return "服务端地址必须使用 https://"
    }
}
