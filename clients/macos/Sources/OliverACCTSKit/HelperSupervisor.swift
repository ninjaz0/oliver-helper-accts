import CryptoKit
import Foundation

/// Supervises the embedded `accts-agent serve-local` child process on the user's Mac.
public final class HelperSupervisor: @unchecked Sendable {
    public let stateDir: String
    public let socketPath: String

    private let lock = NSLock()
    private var process: Process?
    private var processGen: UInt64 = 0
    private var stopping = false
    private var onExit: (@Sendable (Int32) -> Void)?

    public init(stateDir: String? = nil, socketPath: String? = nil) {
        let resolvedState = stateDir
            ?? ProcessInfo.processInfo.environment["OLIVER_ACCTS_STATE_DIR"]
            ?? Self.defaultStateDir()
        self.stateDir = resolvedState
        self.socketPath = socketPath
            ?? ProcessInfo.processInfo.environment["OLIVER_ACCTS_SOCKET"]
            ?? Self.defaultSocketPath(stateDir: resolvedState)
    }

    public static func defaultStateDir() -> String {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/Application Support")
        return base.appendingPathComponent("oliver-accts", isDirectory: true).path
    }

    public static func defaultSocketPath(stateDir: String) -> String {
        let preferred = (stateDir as NSString).appendingPathComponent("agent.sock")
        if preferred.utf8.count < 96 {
            return preferred
        }
        let digest = SHA256.hash(data: Data(stateDir.utf8)).prefix(6).map { String(format: "%02x", $0) }.joined()
        return (NSTemporaryDirectory() as NSString).appendingPathComponent("oliver-accts-\(getuid())-\(digest).sock")
    }

    public static func locateHelperBinary() -> String? {
        let fm = FileManager.default
        if let envPath = ProcessInfo.processInfo.environment["OLIVER_ACCTS_HELPER"],
           fm.isExecutableFile(atPath: envPath) {
            return envPath
        }
        let bundled = Bundle.main.bundleURL
            .appendingPathComponent("Contents/Helpers/accts-agent")
            .path
        if fm.isExecutableFile(atPath: bundled) {
            return bundled
        }
        let execDir = Bundle.main.executableURL?.deletingLastPathComponent()
        let candidates: [String] = [
            execDir?.appendingPathComponent("accts-agent").path,
            URL(fileURLWithPath: fm.currentDirectoryPath).appendingPathComponent("bin/accts-agent").path,
            URL(fileURLWithPath: fm.currentDirectoryPath).appendingPathComponent("../../bin/accts-agent").standardizedFileURL.path,
            "/usr/local/bin/accts-agent",
            "/opt/homebrew/bin/accts-agent"
        ].compactMap { $0 }

        for c in candidates {
            if fm.isExecutableFile(atPath: c) {
                return c
            }
        }
        return nil
    }

    private func openStderrHandle() -> FileHandle {
        let logPath = (stateDir as NSString).appendingPathComponent("agent.log")
        let fm = FileManager.default
        if let attrs = try? fm.attributesOfItem(atPath: logPath),
           let size = attrs[.size] as? NSNumber,
           size.intValue > 2 * 1024 * 1024 {
            try? Data().write(to: URL(fileURLWithPath: logPath), options: .atomic)
        }
        if !fm.fileExists(atPath: logPath) {
            fm.createFile(atPath: logPath, contents: nil, attributes: [.posixPermissions: 0o600])
        } else {
            try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: logPath)
        }
        if let fh = FileHandle(forWritingAtPath: logPath) {
            _ = try? fh.seekToEnd()
            return fh
        }
        return FileHandle.nullDevice
    }

    public func start(onUnexpectedExit: @escaping @Sendable (Int32) -> Void) throws {
        let alreadyRunning: Bool = lock.withLock {
            stopping = false
            onExit = onUnexpectedExit
            return process?.isRunning == true
        }
        if alreadyRunning { return }

        try FileManager.default.createDirectory(atPath: stateDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: stateDir)

        guard let bin = Self.locateHelperBinary() else {
            throw IPCError.connectFailed("未找到后台核心程序 accts-agent")
        }

        let p = Process()
        p.executableURL = URL(fileURLWithPath: bin)
        p.arguments = ["-state-dir", stateDir, "-socket", socketPath, "serve-local"]
        p.standardOutput = FileHandle.nullDevice
        let errHandle = openStderrHandle()
        p.standardError = errHandle

        let gen: UInt64 = lock.withLock {
            processGen += 1
            return processGen
        }

        p.terminationHandler = { [weak self] proc in
            if errHandle !== FileHandle.nullDevice {
                try? errHandle.close()
            }
            guard let self else { return }
            let handler: (@Sendable (Int32) -> Void)? = self.lock.withLock {
                guard self.processGen == gen else { return nil }
                if self.process === proc {
                    self.process = nil
                }
                return self.stopping ? nil : self.onExit
            }
            handler?(proc.terminationStatus)
        }

        try p.run()
        lock.withLock {
            process = p
        }
    }

    public func stop() {
        let proc: Process? = lock.withLock {
            stopping = true
            processGen += 1
            let p = process
            process = nil
            return p
        }
        guard let proc, proc.isRunning else { return }
        proc.terminate()
        let deadline = Date().addingTimeInterval(3.0)
        while proc.isRunning && Date() < deadline {
            Thread.sleep(forTimeInterval: 0.03)
        }
        if proc.isRunning {
            kill(proc.processIdentifier, SIGKILL)
        }
    }
}
