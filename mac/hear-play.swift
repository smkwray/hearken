// Receive-only 48 kHz stereo PCM playback on the Mac's default output.
import AVFoundation
import Darwin
import Foundation

// The system atomic operations keep the real-time callback lock-free and
// support the same macOS versions as the bridge.
final class AtomicCounter {
    private let storage = UnsafeMutablePointer<Int64>.allocate(capacity: 1)

    init() { storage.initialize(to: 0) }

    deinit {
        storage.deinitialize(count: 1)
        storage.deallocate()
    }

    func load() -> Int { Int(OSAtomicAdd64Barrier(0, storage)) }
    func add(_ amount: Int) { _ = OSAtomicAdd64Barrier(Int64(amount), storage) }
    func store(_ value: Int) {
        while !OSAtomicCompareAndSwap64Barrier(Int64(load()), Int64(value), storage) {}
    }
    // Raise to value with one attempt, so the render thread never loops; a lost
    // race with take() only drops one callback from a telemetry peak.
    func raise(_ value: Int) {
        let current = load()
        if value > current { _ = OSAtomicCompareAndSwap64Barrier(Int64(current), Int64(value), storage) }
    }
    func take() -> Int {
        while true {
            let current = load()
            if OSAtomicCompareAndSwap64Barrier(Int64(current), 0, storage) { return current }
        }
    }
}

func finish(_ message: String, status: Int32 = 1) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(status)
}

// One network producer and one Core Audio consumer. Publish a frame only after
// writing both channels, then make its slot reusable only after copying it out.
final class Playout {
    static let rate = 48_000
    static let fade = 240 // 5 ms
    let written = AtomicCounter()
    let consumed = AtomicCounter()
    let closed = AtomicCounter()
    let underruns = AtomicCounter()
    let activeUnderruns = AtomicCounter()
    let rendered = AtomicCounter()
    private let target: Int
    private let capacity: Int
    private let pcm: UnsafeMutablePointer<SIMD2<Float>>
    // The render thread owns these fields.
    private var playing = false
    private var envelope = 0
    private var quietFrames = fade * 20

    init(targetMs: Int) {
        target = Self.rate * targetMs / 1000
        capacity = target + Self.rate / 10
        pcm = .allocate(capacity: capacity)
        pcm.initialize(repeating: .zero, count: capacity)
    }

    deinit {
        pcm.deinitialize(count: capacity)
        pcm.deallocate()
    }

    func append(_ samples: [Int16], frames: Int) -> Bool {
        let end = written.load()
        if end - consumed.load() + frames > capacity { return false }
        for i in 0..<frames {
            pcm[(end + i) % capacity] = SIMD2(
                Float(Int16(littleEndian: samples[2 * i])) / 32_768,
                Float(Int16(littleEndian: samples[2 * i + 1])) / 32_768)
        }
        written.add(frames)
        return true
    }

    func render(_ frames: Int, left: UnsafeMutablePointer<Float>, right: UnsafeMutablePointer<Float>) {
        let start = consumed.load()
        let available = written.load() - start
        let ending = closed.load() != 0
        if available >= target || (ending && available > 0) { playing = true }
        let count = playing ? min(available, frames) : 0
        for i in 0..<count {
            let sample = pcm[(start + i) % capacity]
            // Keep envelope continuity if fresh PCM arrives mid-fade.
            envelope = min(envelope + 1, Self.fade, available - i - 1)
            let multiplier = Float(envelope) / Float(Self.fade)
            left[i] = sample.x * multiplier
            right[i] = sample.y * multiplier
            if max(abs(sample.x), abs(sample.y)) > 0.0005 {
                quietFrames = 0
            } else {
                quietFrames = min(quietFrames + 1, Self.fade * 20)
            }
        }
        for i in count..<frames {
            left[i] = 0
            right[i] = 0
        }
        if playing && count == available {
            if !ending {
                underruns.add(1)
                if quietFrames < Self.fade * 20 {
                    activeUnderruns.add(1)
                }
            }
            playing = false
            envelope = 0
            quietFrames = Self.fade * 20
        }
        if count > 0 { consumed.add(count) }
        rendered.add(frames)
    }
}

let rawArgs = CommandLine.arguments
let wireTest = rawArgs.count > 2 && rawArgs.last == "--wire-test" && (rawArgs[1] == "127.0.0.1" || rawArgs[1] == "--unix")
let args = wireTest ? Array(rawArgs.dropLast()) : rawArgs
if Array(args.dropFirst()) == ["--self-test", "network-play"] {
    print("network-play-v1")
    exit(0)
}
let buffered = args.count == 7 && args[1] == "--unix" && args[5] == "--recv-buffer"
guard (args.count == 5 || buffered),
      let timeoutMs = Int(args[3]), (2000...120000).contains(timeoutMs),
      let gain = Float(args[4]), (0...1).contains(gain) else {
    finish("usage: hear-play <local IPv4> <port> <timeout ms> <gain> or hear-play --unix <path> <timeout ms> <gain> --recv-buffer <bytes>")
}
let receiveBuffer: Int32 = buffered ? (Int32(args[6]) ?? 0) : 0
if buffered && !(1...65_536).contains(receiveBuffer) { finish("invalid receive buffer") }

func limitReceiveBuffer(_ fd: Int32) -> Int32 {
    var size = receiveBuffer
    var length = socklen_t(MemoryLayout.size(ofValue: size))
    guard setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &size, length) == 0,
          getsockopt(fd, SOL_SOCKET, SO_RCVBUF, &size, &length) == 0,
          size > 0, size <= receiveBuffer * 2 else {
        finish("could not limit loopback receive buffer")
    }
    return size
}

func bindPlayer() -> Int32 {
    let fd = socket(buffered ? AF_UNIX : AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { finish("socket: \(String(cString: strerror(errno)))") }
    let result: Int32
    if buffered {
        _ = limitReceiveBuffer(fd)
        var local = sockaddr_un()
        local.sun_family = sa_family_t(AF_UNIX)
        let path = args[2].utf8CString
        guard path.count <= MemoryLayout.size(ofValue: local.sun_path) else { finish("playback socket path too long") }
        path.withUnsafeBytes { bytes in
            withUnsafeMutableBytes(of: &local.sun_path) { $0.copyBytes(from: bytes) }
        }
        let len = socklen_t(MemoryLayout<sockaddr_un>.offset(of: \sockaddr_un.sun_path)! + path.count)
        local.sun_len = UInt8(len)
        result = withUnsafePointer(to: &local) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, len) }
        }
    } else {
        guard let port = UInt16(args[2]), port > 0 else { finish("invalid port") }
        var local = sockaddr_in()
        local.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        local.sin_family = sa_family_t(AF_INET)
        local.sin_port = port.bigEndian
        guard inet_pton(AF_INET, args[1], &local.sin_addr) == 1 else { finish("invalid local IPv4") }
        var yes: Int32 = 1
        guard setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &yes, socklen_t(MemoryLayout.size(ofValue: yes))) == 0
        else { finish("setsockopt: \(String(cString: strerror(errno)))") }
        result = withUnsafePointer(to: &local) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
        }
    }
    guard result == 0 else { finish("bind: \(String(cString: strerror(errno)))") }
    return fd
}

let listener = bindPlayer()
func acceptPlayer() -> Int32 {
    guard listen(listener, 1) == 0 else { finish("listen: \(String(cString: strerror(errno)))") }
    let peer = accept(listener, nil, nil)
    guard peer >= 0 else { finish("accept: \(String(cString: strerror(errno)))") }
    close(listener)
    if buffered {
        let size = limitReceiveBuffer(peer)
        FileHandle.standardError.write(Data("loopback receive buffer=\(size)\n".utf8))
    }
    var timeout = timeval(tv_sec: timeoutMs / 1000, tv_usec: Int32(timeoutMs % 1000 * 1000))
    guard setsockopt(peer, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout.size(ofValue: timeout))) == 0
    else { finish("read timeout: \(String(cString: strerror(errno)))") }
    return peer
}

func readPCM(_ fd: Int32, into samples: inout [Int16]) -> (Int, String?) {
    var filled = 0
    let count = samples.count * MemoryLayout<Int16>.size
    let reason = samples.withUnsafeMutableBytes { raw -> String? in
        while filled < count {
            let n = recv(fd, raw.baseAddress!.advanced(by: filled), count - filled, 0)
            if n > 0 { filled += n; continue }
            if n < 0 && errno == EINTR { continue }
            return n == 0 ? "peer closed" : String(cString: strerror(errno))
        }
        return nil
    }
    return (filled, reason)
}

let frames = 960
var samples = [Int16](repeating: 0, count: frames * 2)
if wireTest {
    let peer = acceptPlayer()
    while true {
        let (count, end) = readPCM(peer, into: &samples)
        if count > 0 {
            samples.withUnsafeBytes { FileHandle.standardOutput.write(Data($0.prefix(count))) }
        }
        if let end = end {
            close(peer)
            exit(end == "peer closed" ? 0 : 1)
        }
    }
}

let rawTarget = ProcessInfo.processInfo.environment["BRIDGE_PLAYOUT_MS"] ?? "140"
guard let targetMs = Int(rawTarget), (50...240).contains(targetMs) else {
    finish("BRIDGE_PLAYOUT_MS must be between 50 and 240 ms")
}
let playout = Playout(targetMs: targetMs)
// Link volume: the daemon changes it live with "gain <0..1>" lines on stdin.
// The render callback ramps from its last gain to the new one across one
// callback, so a change never clicks and nothing restarts.
let liveGain = AtomicCounter() // link gain × 1e6, set from stdin
liveGain.store(Int((gain * 1_000_000).rounded()))
var renderGain = gain // owned by the render thread
let outPeak = AtomicCounter() // highest output sample × 1e6 since the last report
Thread.detachNewThread {
    while let line = readLine() {
        if line.hasPrefix("gain "), let g = Float(line.dropFirst(5)), (0...1).contains(g) {
            liveGain.store(Int((g * 1_000_000).rounded()))
            FileHandle.standardError.write(Data("gain=\(line.dropFirst(5))\n".utf8))
        } else {
            FileHandle.standardError.write(Data("ignored control line\n".utf8))
        }
    }
}
let engine = AVAudioEngine()
let format = AVAudioFormat(standardFormatWithSampleRate: Double(Playout.rate), channels: 2)!
let source = AVAudioSourceNode(format: format) { _, _, count, output in
    let buffers = UnsafeMutableAudioBufferListPointer(output)
    guard buffers.count == 2,
          let left = buffers[0].mData?.assumingMemoryBound(to: Float.self),
          let right = buffers[1].mData?.assumingMemoryBound(to: Float.self) else {
        return kAudio_ParamError
    }
    playout.render(Int(count), left: left, right: right)
    let target = Float(liveGain.load()) / 1_000_000
    let from = renderGain
    if from != 1 || target != 1 {
        let n = Int(count)
        for i in 0..<n {
            let g = from + (target - from) * Float(i + 1) / Float(n)
            left[i] *= g
            right[i] *= g
        }
    }
    renderGain = target
    var peak: Float = 0
    for i in 0..<Int(count) { peak = max(peak, abs(left[i]), abs(right[i])) }
    outPeak.raise(Int(peak * 1_000_000))
    return noErr
}
engine.attach(source)
engine.connect(source, to: engine.mainMixerNode, format: format)
let observer = NotificationCenter.default.addObserver(forName: .AVAudioEngineConfigurationChange,
                                                      object: engine, queue: nil) { _ in
    finish("output configuration changed; reopening")
}
do { try engine.start() } catch { finish("output start: \(error)") }

// Hold off the sender until the device clock is running. Bluetooth startup can
// take seconds, which would otherwise leave stale audio in the TCP receive queue.
let ready = DispatchTime.now().uptimeNanoseconds + 5_000_000_000
while playout.rendered.load() == 0 {
    guard DispatchTime.now().uptimeNanoseconds < ready else { finish("output did not start rendering") }
    usleep(5_000)
}
let peer = acceptPlayer()

// Device callbacks only copy/fade. All socket reads, telemetry, and backpressure
// run here. The audio callback only reads from the bounded PCM queue.
let reportMs = Int(ProcessInfo.processInfo.environment["BRIDGE_REPORT_MS"] ?? "") ?? 5000
guard (100...60000).contains(reportMs) else { finish("BRIDGE_REPORT_MS must be between 100 and 60000") }
var nextReport = DispatchTime.now().uptimeNanoseconds
var maxGapMs = 0
func report() {
    let queued = playout.written.load() - playout.consumed.load()
    FileHandle.standardError.write(Data(("playout target_ms=\(targetMs) queue_ms=\(queued / 48) "
        + "received_frames=\(playout.written.load()) "
        + "played_frames=\(playout.consumed.load()) "
        + "render_frames=\(playout.rendered.load()) "
        + "underruns=\(playout.underruns.load()) "
        + "active_underruns=\(playout.activeUnderruns.load()) "
        + "max_read_wait_ms=\(maxGapMs) "
        + "out_peak_ppm=\(outPeak.take())\n").utf8))
    maxGapMs = 0
}

while true {
    let readStart = DispatchTime.now().uptimeNanoseconds
    let (filled, end) = readPCM(peer, into: &samples)
    let now = DispatchTime.now().uptimeNanoseconds
    maxGapMs = max(maxGapMs, Int((now - readStart) / 1_000_000))
    if filled >= 4 {
        let deadline = now + 2_000_000_000
        while !playout.append(samples, frames: filled / 4) {
            guard DispatchTime.now().uptimeNanoseconds < deadline else { finish("render stalled; reopening") }
            usleep(2_000)
        }
    }
    if now >= nextReport {
        report()
        nextReport = now + UInt64(reportMs) * 1_000_000
    }
    if let reason = end {
        if reason == "peer closed" {
            playout.closed.add(1)
            let deadline = now + 2_000_000_000
            let written = playout.written.load()
            while playout.consumed.load() < written {
                guard DispatchTime.now().uptimeNanoseconds < deadline else { finish("output drain timed out") }
                usleep(2_000)
            }
            if written > 0 {
                let drain = min(0.5, max(0.05, engine.outputNode.presentationLatency + 0.05))
                usleep(useconds_t(drain * 1_000_000))
            }
        }
        report()
        finish("\(reason); trailing_bytes=\(filled % 4)", status: reason == "peer closed" && filled % 4 == 0 ? 0 : 1)
    }
}
