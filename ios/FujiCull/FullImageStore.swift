import ImageIO
import UIKit

// FullImageStore is the full-frame viewer's image buffer — the client-side
// analogue of the engine's "150 ahead / 50 behind" disk buffer, and the
// full-image counterpart to ThumbCache.
//
// It has two tiers, because a 26 MP frame costs ~104 MB decoded but only
// ~16 MB as JPEG bytes:
//
//   near  — decoded UIImages in an NSCache, so a page renders on frame ONE
//           (no black flash, no spinner). Only a handful fit in memory.
//   far   — raw JPEG bytes on disk in the session's URLCache. Cheap, so the
//           window can be wide; a hit here skips the network entirely and
//           only pays the ~0.2s decode.
//
// The tiers are sized to match: `decodeAhead`/`decodeBehind` never exceed what
// `totalCostLimit` can actually hold, or prefetching would evict the very
// frames it just warmed — which looked exactly like "no prefetch at all".
//
// An engine on this device (loopback) changes the arithmetic. Its buffer is
// already a far tier of originals on local disk, so the far tier here would
// only copy them; and a preview from it costs the in-process engine a pure-Go
// decode, resize and re-encode of the whole frame — over half a second of CPU
// per shot — where ImageIO decodes the original straight to screen size in a
// fraction of that (JPEG's own downscaled decode). So against a loopback
// engine a preview is made here, from the original, and nothing is copied to
// the disk cache. A remote host keeps sending previews: there the bytes
// crossing the network are the cost that matters.
final class FullImageStore {
    static let shared = FullImageStore()

    /// Long edge to request from the host. Sized above the screen's own
    /// resolution so fit-to-screen is still pixel-for-pixel; the engine snaps
    /// it up to its nearest cached size.
    static let previewMax: Int = {
        let b = UIScreen.main.nativeBounds
        return Int(max(b.width, b.height))
    }()

    /// Decoded frames kept ahead of / behind the viewer cursor. A preview
    /// decodes to ~27 MB against a full frame's ~104 MB, so the same memory
    /// budget holds several times more of them.
    static let decodeAhead = 4
    static let decodeBehind = 2
    /// Raw-JPEG (disk) window. Ahead-biased: culling runs forwards.
    static let warmAhead = 20
    static let warmBehind = 6
    /// Original-frame window, warmed only while the viewer is zoomed — these
    /// are ~12 MB each, so the window stays tight. Comparing a burst at one
    /// crop steps shot to shot, and each step wants real pixels on arrival.
    static let fullAhead = 2
    static let fullBehind = 1

    private let cache = NSCache<NSString, UIImage>()
    /// Originals, for zoom, kept apart from the previews: at ~104 MB each a
    /// couple of them would otherwise evict the whole preview window, and
    /// zooming through a burst would leave every flick back to re-decode.
    private let fullCache = NSCache<NSString, UIImage>()
    private let lock = NSLock()
    private var decoding = Set<String>()
    /// Loads in flight, so a flick onto a frame the prefetcher is already
    /// fetching joins that load instead of fetching and decoding it again.
    private var inflight: [String: Task<UIImage?, Never>] = [:]
    private var warming = Set<String>()
    /// Frames already pulled to disk. Every page change re-runs the wide sweep,
    /// so without this each swipe would re-read the whole window off disk.
    /// Bounded well under the URLCache's own capacity; if a note here outlives
    /// the cached bytes the on-demand load just re-fetches.
    private var warmed = Set<String>()
    private var warmedOrder: [String] = []
    private static let warmedCap = 300

    /// Separate lanes so the near tier is never stuck behind a dozen far-tier
    /// fetches. Their sum stays under httpMaximumConnectionsPerHost.
    private let nearGate = Gate(limit: 2)
    private let farGate = Gate(limit: 4)

    /// Full images get their own session: a big disk cache, and a connection
    /// pool the thumbnail flood can't starve (the same reasoning as the
    /// engine's control session).
    let session: URLSession
    /// Loopback: the engine's own buffer is the disk cache, so nothing is
    /// stored a second time.
    private let localSession: URLSession

    init() {
        // Previews decode to ~20-27 MB each; budget by bytes. NSCache also
        // drops under pressure. Keep in step with decodeAhead + decodeBehind
        // + the current one.
        cache.totalCostLimit = 448 << 20
        fullCache.countLimit = 2

        let cfg = URLSessionConfiguration.default
        // URLCache refuses to store any response bigger than ~5% of its disk
        // capacity, so a 16 MB frame needs GBs of headroom to be cached at all.
        // At 256 MB (the old shared cache) full images were silently never
        // stored, and every revisit re-fetched over the network. Its memory
        // tier is kept small: the decoded cache above is what serves repeats,
        // and a second in-memory copy of the bytes buys nothing.
        cfg.urlCache = URLCache(memoryCapacity: 8 << 20,
                                diskCapacity: 6 << 30,
                                directory: nil)
        // A shot's pixels never change under its id, and the engine marks the
        // response immutable — prefer the disk copy without revalidating.
        cfg.requestCachePolicy = .returnCacheDataElseLoad
        cfg.httpMaximumConnectionsPerHost = 6
        cfg.timeoutIntervalForRequest = 30
        session = URLSession(configuration: cfg)

        let local = URLSessionConfiguration.default
        local.urlCache = nil
        local.requestCachePolicy = .reloadIgnoringLocalCacheData
        local.httpMaximumConnectionsPerHost = 6
        // the engine waits for a frame to come off the camera before answering
        local.timeoutIntervalForRequest = 120
        localSession = URLSession(configuration: local)
    }

    /// The engine runs on this device: see the type comment.
    static func isLoopback(_ url: URL) -> Bool {
        let h = url.host ?? ""
        return h == "127.0.0.1" || h == "localhost" || h == "::1"
    }

    /// The `max` a preview URL asks for, or nil for an original.
    private static func previewMax(of url: URL) -> Int? {
        URLComponents(url: url, resolvingAgainstBaseURL: false)?
            .queryItems?.first(where: { $0.name == "max" })?.value.flatMap(Int.init)
    }

    private func cacheFor(_ url: URL) -> NSCache<NSString, UIImage> {
        Self.previewMax(of: url) == nil ? fullCache : cache
    }

    // MARK: - memory tier

    func image(for url: URL) -> UIImage? {
        cacheFor(url).object(forKey: url.absoluteString as NSString)
    }

    /// Cache an image the viewer just decoded on-demand, so paging back to it
    /// (or re-showing after a page rebuild) is instant.
    func remember(_ img: UIImage, for url: URL) {
        let cost = Int(img.size.width * img.size.height * img.scale * img.scale * 4)
        cacheFor(url).setObject(img, forKey: url.absoluteString as NSString, cost: cost)
    }

    // MARK: - loading

    /// Fetch (disk cache first, then network) and force-decode off the main
    /// thread. Returns a ready-to-draw bitmap, or nil if the fetch failed.
    /// Concurrent loads of one URL share a single fetch and decode.
    func load(_ url: URL) async -> UIImage? {
        if let hit = image(for: url) { return hit }
        let key = url.absoluteString
        lock.lock()
        if let running = inflight[key] {
            lock.unlock()
            return await running.value
        }
        // detached: never on the caller's actor, whatever that is — the
        // decode below is synchronous work
        let task = Task<UIImage?, Never>.detached(priority: Task.currentPriority) { [self] in
            let img = await fetchAndDecode(url)
            if let img { remember(img, for: url) }
            lock.lock()
            inflight[key] = nil
            lock.unlock()
            return img
        }
        inflight[key] = task
        lock.unlock()
        return await task.value
    }

    private func fetchAndDecode(_ url: URL) async -> UIImage? {
        if Self.isLoopback(url) {
            // a preview made here from the original (see the type comment);
            // an original as is, but not copied into the disk cache
            let max = Self.previewMax(of: url)
            var src = url
            if max != nil, var c = URLComponents(url: url, resolvingAgainstBaseURL: false) {
                c.queryItems = c.queryItems?.filter { $0.name != "max" }
                src = c.url ?? url
            }
            guard let (data, resp) = try? await localSession.data(from: src),
                  (resp as? HTTPURLResponse)?.statusCode == 200 else { return nil }
            if let max { return Self.downsample(data, to: max) }
            guard let raw = UIImage(data: data) else { return nil }
            return await raw.byPreparingForDisplay()
        }
        guard let (data, resp) = try? await session.data(from: url),
              (resp as? HTTPURLResponse)?.statusCode == 200,
              let raw = UIImage(data: data) else { return nil }
        // byPreparingForDisplay decodes now, off the main thread, so the
        // first draw doesn't stall (a stall reads as a flash too)
        return await raw.byPreparingForDisplay()
    }

    /// Decodes a JPEG straight to `maxPixel` on the long edge, upright: what
    /// the engine's preview would hold, at JPEG's scaled-decode cost rather
    /// than a full-frame one. Forced to decode now, off the main thread.
    static func downsample(_ data: Data, to maxPixel: Int) -> UIImage? {
        guard let src = CGImageSourceCreateWithData(data as CFData,
                                                    [kCGImageSourceShouldCache: false] as CFDictionary),
              let cg = CGImageSourceCreateThumbnailAtIndex(src, 0, [
                  kCGImageSourceCreateThumbnailFromImageAlways: true,
                  kCGImageSourceCreateThumbnailWithTransform: true,
                  kCGImageSourceShouldCacheImmediately: true,
                  kCGImageSourceThumbnailMaxPixelSize: maxPixel,
              ] as CFDictionary) else { return nil }
        return UIImage(cgImage: cg)
    }

    // MARK: - prefetch tiers

    /// Near tier: fetch + decode `url` so the next flick lands on a ready
    /// bitmap. No-op if it's already cached or in flight.
    func prefetch(_ url: URL) {
        let key = url.absoluteString
        if image(for: url) != nil { return }
        lock.lock()
        if decoding.contains(key) { lock.unlock(); return }
        decoding.insert(key)
        lock.unlock()

        Task.detached(priority: .utility) { [self] in
            await nearGate.acquire()
            let ok = await load(url) != nil
            await nearGate.release()
            lock.lock()
            decoding.remove(key)
            // decoded implies its bytes are on disk — the far tier can skip it
            if ok { noteWarmedLocked(key) }
            lock.unlock()
        }
    }

    /// Far tier: pull the JPEG bytes into the disk cache without decoding, so
    /// a jump into this range costs a decode instead of a LAN round-trip.
    /// This is the client's version of the engine buffering ahead of you.
    func warm(_ url: URL) {
        // a loopback engine's buffer already is this tier
        if Self.isLoopback(url) { return }
        let key = url.absoluteString
        if image(for: url) != nil { return }
        lock.lock()
        if warmed.contains(key) || warming.contains(key) || decoding.contains(key) {
            lock.unlock()
            return
        }
        warming.insert(key)
        lock.unlock()

        Task.detached(priority: .background) { [self] in
            await farGate.acquire()
            var req = URLRequest(url: url)
            // If it's already on disk this returns without touching the network.
            req.cachePolicy = .returnCacheDataElseLoad
            let ok = (try? await session.data(for: req)) != nil
            await farGate.release()
            lock.lock()
            warming.remove(key)
            if ok { noteWarmedLocked(key) }
            lock.unlock()
        }
    }
}

extension FullImageStore {
    /// Record that `key`'s bytes are on disk, trimming the oldest notes.
    /// Caller holds `lock`.
    fileprivate func noteWarmedLocked(_ key: String) {
        guard !warmed.contains(key) else { return }
        warmed.insert(key)
        warmedOrder.append(key)
        if warmedOrder.count > Self.warmedCap {
            warmed.subtract(warmedOrder.prefix(100))
            warmedOrder.removeFirst(100)
        }
    }
}

/// Minimal async semaphore — bounds how many prefetches share the link at
/// once, without blocking a cooperative thread.
actor Gate {
    private let limit: Int
    private var active = 0
    private var waiters: [CheckedContinuation<Void, Never>] = []

    init(limit: Int) { self.limit = limit }

    func acquire() async {
        if active < limit { active += 1; return }
        await withCheckedContinuation { waiters.append($0) }
    }

    func release() {
        if waiters.isEmpty { active -= 1 } else { waiters.removeFirst().resume() }
    }
}
