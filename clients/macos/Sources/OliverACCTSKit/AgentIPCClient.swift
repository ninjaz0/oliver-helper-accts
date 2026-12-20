import Darwin
import Foundation

public enum IPCError: LocalizedError, Sendable {
    case socketPathTooLong(String)
    case notConnected
    case connectFailed(String)
    case timedOut
    case remoteError(String)
    case invalidResponse

    public var errorDescription: String? {
        switch self {
        case .socketPathTooLong(let p): return "本地通信路径过长: \(p)"
        case .notConnected: return "后台服务未连接"
        case .connectFailed(let msg): return "连接后台服务失败: \(msg)"
        case .timedOut: return "后台操作超时，请重试"
        case .remoteError(let msg): return msg
        case .invalidResponse: return "后台服务返回了无效响应"
        }
    }
}

private struct IPCEnvelope<T: Encodable>: Encodable {
    let id: String
    let method: String
    let params: T?
}

private struct EmptyIPCParams: Encodable, Sendable {}

/// Each live socket connection owns its own FD, pending continuations, and single close lifecycle.
/// `shutdown` wakes the reader without closing; ONLY the reader loop closes the FD once upon exit.
private final class IPCConnection: @unchecked Sendable {
    let gen: UInt64
    let fd: Int32
    private let lock = NSLock()
    private var closed = false
    private var pending: [String: CheckedContinuation<Data, Error>] = [:]

    init(gen: UInt64, fd: Int32) {
        self.gen = gen
        self.fd = fd
    }

    func register(id: String, cont: CheckedContinuation<Data, Error>) -> Bool {
        lock.withLock {
            guard !closed else { return false }
            pending[id] = cont
            return true
        }
    }

    func take(id: String) -> CheckedContinuation<Data, Error>? {
        lock.withLock {
            pending.removeValue(forKey: id)
        }
    }

    func signalShutdown() {
        let shouldShutdown = lock.withLock {
            if closed { return false }
            closed = true
            return true
        }
        if shouldShutdown {
            Darwin.shutdown(fd, SHUT_RDWR)
        }
    }

    func finishAllPending(error: Error) {
        let waiting: [String: CheckedContinuation<Data, Error>] = lock.withLock {
            closed = true
            let w = pending
            pending.removeAll()
            return w
        }
        for (_, cont) in waiting {
            cont.resume(throwing: error)
        }
    }
}

/// Same-UID Unix Domain Socket NDJSON client communicating with `accts-agent serve-local`.
public final class AgentIPCClient: @unchecked Sendable {
    private static let maxLineBytes = 4 * 1024 * 1024

    private let socketPath: String
    private let lock = NSLock()
    private let ioQueue = DispatchQueue(label: "com.oliver.accts.ipc.io", qos: .userInitiated)
    private let readQueue = DispatchQueue(label: "com.oliver.accts.ipc.read", qos: .userInitiated)

    private var current: IPCConnection?
    private var nextGen: UInt64 = 0
    private var seq: Int = 0
    private var snapshotHandler: (@Sendable (LocalSnapshot) -> Void)?
    private var disconnectHandler: (@Sendable () -> Void)?
    private var updateProgressHandler: (@Sendable (UpdateProgress) -> Void)?

    public init(socketPath: String) {
        self.socketPath = socketPath
    }

    deinit {
        disconnect()
    }

    public func setHandlers(
        onSnapshot: @escaping @Sendable (LocalSnapshot) -> Void,
        onDisconnect: @escaping @Sendable () -> Void
    ) {
        lock.withLock {
            snapshotHandler = onSnapshot
            disconnectHandler = onDisconnect
        }
    }

    /// Receives `update_progress` push events while a self-update runs.
    public func setUpdateProgressHandler(_ handler: @escaping @Sendable (UpdateProgress) -> Void) {
        lock.withLock {
            updateProgressHandler = handler
        }
    }

    public var isConnected: Bool {
        lock.withLock { current != nil }
    }

    public func connect() throws {
        let sock = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard sock >= 0 else {
            throw IPCError.connectFailed(String(cString: strerror(errno)))
        }
        var noSigPipe: Int32 = 1
        setsockopt(sock, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let cStr = Array(socketPath.utf8CString)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard cStr.count <= maxLen else {
            Darwin.close(sock)
            throw IPCError.socketPathTooLong(socketPath)
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            cStr.withUnsafeBytes { src in
                raw.copyBytes(from: src)
            }
        }

        let res = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.connect(sock, sa, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard res == 0 else {
            let msg = String(cString: strerror(errno))
            Darwin.close(sock)
            throw IPCError.connectFailed(msg)
        }

        let (conn, prev): (IPCConnection, IPCConnection?) = lock.withLock {
            nextGen += 1
            let next = IPCConnection(gen: nextGen, fd: sock)
            let old = current
            current = next
            return (next, old)
        }
        prev?.signalShutdown()

        readQueue.async { [weak self] in
            self?.readLoop(conn: conn)
        }
    }

    public func connectAsync() async throws {
        try await withCheckedThrowingContinuation { (cont: CheckedContinuation<Void, Error>) in
            ioQueue.async { [weak self] in
                guard let self else {
                    cont.resume(throwing: IPCError.notConnected)
                    return
                }
                do {
                    try self.connect()
                    cont.resume()
                } catch {
                    cont.resume(throwing: error)
                }
            }
        }
    }

    public func disconnect() {
        let old: IPCConnection? = lock.withLock {
            let c = current
            current = nil
            return c
        }
        old?.signalShutdown()
        old?.finishAllPending(error: IPCError.notConnected)
    }

    public func callRaw(method: String, timeoutSeconds: TimeInterval = 35) async throws -> Data {
        return try await sendRequest(method: method, params: Optional<EmptyIPCParams>.none, timeoutSeconds: timeoutSeconds)
    }

    public func callRaw<P: Encodable & Sendable>(method: String, params: P, timeoutSeconds: TimeInterval = 35) async throws -> Data {
        return try await sendRequest(method: method, params: Optional.some(params), timeoutSeconds: timeoutSeconds)
    }

    private func sendRequest<P: Encodable>(method: String, params: P?, timeoutSeconds: TimeInterval) async throws -> Data {
        let (conn, reqID): (IPCConnection, String) = try lock.withLock {
            guard let c = current else {
                throw IPCError.notConnected
            }
            seq += 1
            return (c, "mac-\(seq)")
        }

        var encoded = try JSONEncoder().encode(IPCEnvelope(id: reqID, method: method, params: params))
        encoded.append(0x0A) // '\n'
        let payload = encoded

        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
                guard conn.register(id: reqID, cont: cont) else {
                    cont.resume(throwing: IPCError.notConnected)
                    return
                }

                // Per-request timeout guard so a stalled helper never locks up busyAction.
                ioQueue.asyncAfter(deadline: .now() + timeoutSeconds) {
                    if let expired = conn.take(id: reqID) {
                        expired.resume(throwing: IPCError.timedOut)
                    }
                }

                ioQueue.async { [weak self] in
                    guard let self else { return }
                    let wrote = self.writeAll(fd: conn.fd, data: payload)
                    if !wrote {
                        if let c = conn.take(id: reqID) {
                            c.resume(throwing: IPCError.notConnected)
                        }
                        conn.signalShutdown()
                    }
                }
            }
        } onCancel: {
            if let c = conn.take(id: reqID) {
                c.resume(throwing: CancellationError())
            }
        }
    }

    public func getSnapshot() async throws -> LocalSnapshot {
        let data = try await callRaw(method: "get_snapshot", timeoutSeconds: 15)
        return try JSONDecoder().decode(LocalSnapshot.self, from: data)
    }

    public func callSnapshot(method: String, timeoutSeconds: TimeInterval = 35) async throws -> LocalSnapshot {
        let data = try await callRaw(method: method, timeoutSeconds: timeoutSeconds)
        return try JSONDecoder().decode(LocalSnapshot.self, from: data)
    }

    public func callSnapshot<P: Encodable & Sendable>(method: String, params: P, timeoutSeconds: TimeInterval = 35) async throws -> LocalSnapshot {
        let data = try await callRaw(method: method, params: params, timeoutSeconds: timeoutSeconds)
        return try JSONDecoder().decode(LocalSnapshot.self, from: data)
    }

    private func writeAll(fd: Int32, data: Data) -> Bool {
        return data.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return false }
            var remaining = rawBuf.count
            var offset = 0
            while remaining > 0 {
                let n = Darwin.write(fd, base.advanced(by: offset), remaining)
                if n <= 0 {
                    if errno == EINTR { continue }
                    return false
                }
                offset += n
                remaining -= n
            }
            return true
        }
    }

    private func readLoop(conn: IPCConnection) {
        var buffer = Data()
        var chunk = [UInt8](repeating: 0, count: 16384)

        while true {
            let n = Darwin.read(conn.fd, &chunk, chunk.count)
            if n > 0 {
                buffer.append(contentsOf: chunk[0..<n])
                if buffer.count > Self.maxLineBytes {
                    break
                }
                while let nl = buffer.firstIndex(of: 0x0A) {
                    let line = Data(buffer[..<nl])
                    buffer.removeSubrange(...nl)
                    if !line.isEmpty {
                        handleLine(line, conn: conn)
                    }
                }
            } else if n == 0 {
                break
            } else {
                if errno == EINTR { continue }
                break
            }
        }

        // Single owner close: ONLY readLoop closes conn.fd, never disconnect().
        Darwin.close(conn.fd)
        conn.finishAllPending(error: IPCError.notConnected)

        let onDisc: (@Sendable () -> Void)? = lock.withLock {
            guard current?.gen == conn.gen else { return nil }
            current = nil
            return disconnectHandler
        }
        onDisc?()
    }

    private func handleLine(_ line: Data, conn: IPCConnection) {
        guard let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any] else {
            return
        }

        if let id = obj["id"] as? String, !id.isEmpty {
            guard let cont = conn.take(id: id) else { return }
            let ok = obj["ok"] as? Bool ?? false
            if ok {
                if let dataVal = obj["data"], let encoded = try? JSONSerialization.data(withJSONObject: dataVal) {
                    cont.resume(returning: encoded)
                } else {
                    cont.resume(returning: Data("{}".utf8))
                }
            } else {
                let errMsg = (obj["error"] as? String) ?? "操作失败"
                cont.resume(throwing: IPCError.remoteError(errMsg))
            }
            return
        }

        if let event = obj["event"] as? String, event == "update_progress",
           let dataVal = obj["data"],
           let encoded = try? JSONSerialization.data(withJSONObject: dataVal),
           let progress = try? JSONDecoder().decode(UpdateProgress.self, from: encoded) {
            let handler: (@Sendable (UpdateProgress) -> Void)? = lock.withLock {
                guard current?.gen == conn.gen else { return nil }
                return updateProgressHandler
            }
            handler?(progress)
            return
        }

        if let event = obj["event"] as? String, event == "snapshot",
           let dataVal = obj["data"],
           let encoded = try? JSONSerialization.data(withJSONObject: dataVal),
           let snap = try? JSONDecoder().decode(LocalSnapshot.self, from: encoded) {
            let handler: (@Sendable (LocalSnapshot) -> Void)? = lock.withLock {
                guard current?.gen == conn.gen else { return nil }
                return snapshotHandler
            }
            handler?(snap)
        }
    }
}
