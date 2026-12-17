import SwiftUI
import AVFoundation

// Immich-style timeline grouping: month sections containing day groups, with
// each shot keeping its catalog index (thumb/orient/immich state strings are
// indexed by shot, not by row).
struct DayGroup: Identifiable {
    let id: String
    let label: String
    // catalog indices, NOT (index, shot) tuples: ForEach re-diffs this array
    // on every render pass, and copying tuple-of-struct arrays (retain/release
    // per string field, ~10k elements for a big day) kept passes longer than
    // the poll period at 24k shots — the probe's hung stacks were exactly
    // swift_arrayInitWithCopy/arrayDestroy. [Int] diffs as a memcmp.
    let cells: [Int]
}

struct MonthGroup: Identifiable {
    let id: String
    let label: String
    let days: [DayGroup]
}

/// Reports poll failures once, not every tick.
///
/// These requests used to be `try?`, so an engine error was indistinguishable
/// from a grid that had simply stopped moving — and the server did not log the
/// failure either, so nothing anywhere said why. The loop runs every ~600ms,
/// which is why this reports the first of each distinct failure and then stays
/// quiet until it changes or clears rather than logging every one.
@MainActor
final class PollReporter {
    private let api: API
    private var key = ""
    private var count = 0
    private var at = Date.distantPast

    init(api: API) { self.api = api }

    func run<T>(_ what: String, _ fetch: () async throws -> T) async -> T? {
        do {
            let v = try await fetch()
            if !key.isEmpty {
                let n = count
                key = ""
                count = 0
                NSLog("[poll] recovered after %d failure(s)", n)
                let api = self.api
                Task { await api.logEvent("poll: recovered after \(n) failure(s)") }
            }
            return v
        } catch {
            count += 1
            let k = "\(what): \((error as NSError).localizedDescription)"
            guard k != key || Date().timeIntervalSince(at) > 30 else { return nil }
            key = k
            at = Date()
            let n = count
            NSLog("[poll] %@", k)
            let api = self.api
            Task { await api.logEvent("poll \(k) — \(n) failure(s) so far") }
            return nil
        }
    }
}

@MainActor
final class GridModel: ObservableObject {
    @Published var shots: [Shot] = []
    @Published var groups: [MonthGroup] = []
    @Published var decisions: [String: String] = [:]
    @Published var counts: [String: Int] = [:]
    @Published var cursor: Int = 0
    @Published private(set) var haveThumbs: Int = 0
    // Videos count toward the engine's thumb total but it can never satisfy
    // them on mobile (no ffmpeg), so their posters — made client-side — are
    // added to the header count; otherwise it sits short forever and reads
    // like a stall.
    @Published private(set) var posterCount: Int = 0
    @Published private(set) var exifKnown: Int = 0
    @Published private(set) var exifTotal: Int = 0
    @Published var sick = false
    @Published var enginePosters = true
    @Published var importing = ""
    @Published var importStatus: ImportStatus?
    @Published var fetchStates: [String: String] = [:]
    @Published var showViewer = false
    @Published var viewerIndex = 0
    // shared viewer zoom/pan: paging keeps the magnification and crop (not
    // @Published — pages read them on load; publishing per pinch/pan frame
    // would re-render the whole viewer tree every touch move)
    var viewerZoom: CGFloat = 1
    var viewerPan: CGSize = .zero
    // coarse "is a page zoomed in" flag — flips only on the 1x↔>1x boundary,
    // so it's cheap to publish. The pager watches it to disable its own
    // horizontal scroll while zoomed: a drag then pans the frame instead of
    // paging, and only a timeline tap / KEEP / REJECT moves to the next shot.
    @Published var viewerZoomed = false
    func setViewerZoomed(_ v: Bool) { if viewerZoomed != v { viewerZoomed = v } }
    /// Shots that are the sharpest frame of their burst (engine-computed).
    @Published private(set) var focusBest: Set<String> = []
    @Published private(set) var cameraID = ""

    @Published private(set) var states: [Character] = []
    @Published private(set) var orientChars: [Character] = []
    @Published private(set) var immichChars: [Character] = []
    private var api: API?
    private var pollTask: Task<Void, Never>?
    private var posterTask: Task<Void, Never>?

    /// The status poll gets the decisions map only when it changed since the
    /// revision handed back. A local edit makes `decisions` differ from that
    /// revision — and a save that failed would leave it differing for good —
    /// so every edit forgets it and the next poll brings the whole map.
    private var decisionsRev = ""
    private var localEdits = 0
    private func editedDecisions() { localEdits += 1; decisionsRev = "" }

    func attach(base: URL?, key: String = "") {
        guard api == nil, let base else { return }
        api = API(base: base, key: key)
    }

    func load() async {
        guard let api else { return }
        let poll = PollReporter(api: api)
        // the catalog can lag readiness for a beat; retry until it lands
        while shots.isEmpty {
            if let st = await poll.run("state", { try await api.fetchState() }), !st.shots.isEmpty {
                // group off the main actor: at 24k shots this pass plus the
                // publish froze first render for ~3s when run inline
                let grouped = await Task.detached(priority: .userInitiated) {
                    Self.group(st.shots)
                }.value
                shots = st.shots
                groups = grouped
                decisions = st.decisions
                decisionsRev = st.decisionsRev ?? ""
                counts = st.counts
                cursor = st.cursor
                cameraID = st.camera ?? ""
                break
            }
            try? await Task.sleep(nanoseconds: 1_000_000_000)
        }
    }

    func startPolling() {
        guard pollTask == nil, let api else { return }
        let poll = PollReporter(api: api)
        pollTask = Task { @MainActor [weak self] in
            var lastHave = -1
            // change-guard every @Published assignment: each one invalidates
            // every observer, and at 24k shots gratuitous invalidations from
            // this loop kept SwiftUI re-rendering longer than the poll period
            var rawStates = "", rawOrient = "", rawImmich = ""
            var sharpTick = 0
            while !Task.isCancelled {
                // Scores creep forward far slower than thumbs, and the payload
                // is a whole map — poll it every ~10th round, not every round.
                if sharpTick % 10 == 0, let s = await poll.run("sharpness", { try await api.fetchSharpness() }), let self {
                    let best = Set(s.best ?? [])
                    if best != self.focusBest { self.focusBest = best }
                }
                sharpTick += 1
                if let t = await poll.run("thumbs", { try await api.fetchThumbs() }), let self {
                    if t.states != rawStates { rawStates = t.states; self.states = Array(t.states) }
                    if t.orient != rawOrient {
                        rawOrient = t.orient
                        self.orientChars = Array(t.orient)
                        self.exifKnown = t.orient.filter { $0 >= "1" && $0 <= "8" }.count
                        self.exifTotal = t.orient.filter { $0 != "-" }.count
                    }
                    if t.immich != rawImmich { rawImmich = t.immich; self.immichChars = Array(t.immich) }
                    if t.have != self.haveThumbs { self.haveThumbs = t.have }
                }
                let rev = self?.decisionsRev ?? "", edits = self?.localEdits ?? 0
                if let st = await poll.run("status", { try await api.fetchStatus(decisionsRev: rev) }), let self {
                    let sick = st.bulkSick || st.partSick
                    if sick != self.sick { self.sick = sick }
                    if st.posters != self.enginePosters { self.enginePosters = st.posters }
                    // An edit made while this poll was out is newer than its
                    // answer; the next poll, revision forgotten, has it.
                    if edits == self.localEdits {
                        if let d = st.decisions, d != self.decisions { self.decisions = d }
                        self.decisionsRev = st.decisionsRev ?? ""
                    }
                    if st.counts != self.counts { self.counts = st.counts }
                    if st.fetch != self.fetchStates { self.fetchStates = st.fetch }
                    if st.importStatus != self.importStatus { self.importStatus = st.importStatus }
                    if st.pending != self.pendingImport { self.pendingImport = st.pending }
                    self.startPosterSweepIfNeeded()
                    // The engine runs in-process: auto-lock suspends the app
                    // and the import with it.
                    let busy = st.importStatus?.running ?? false
                    if UIApplication.shared.isIdleTimerDisabled != busy {
                        UIApplication.shared.isIdleTimerDisabled = busy
                    }
                    if let imp = st.importStatus {
                        // assigned only on change, like everything above: an
                        // import that ended in an error used to re-set the
                        // same message — and re-render every observer — on
                        // every poll from then on
                        var next = self.importing
                        if imp.running {
                            next = "importing \(imp.done)/\(imp.total)"
                        } else if !next.isEmpty, next != "import done" {
                            next = imp.error.isEmpty ? "import done" : imp.error
                        }
                        if next != self.importing { self.importing = next }
                    }
                }
                // poll fast while thumbnails are still landing, then back off
                let have = self?.haveThumbs ?? 0
                let populating = have != lastHave
                lastHave = have
                try? await Task.sleep(nanoseconds: populating ? 600_000_000 : 2_000_000_000)
            }
        }
    }

    // MARK: - per-shot state

    func thumbReady(_ i: Int) -> Bool { i < states.count && states[i] == "1" }
    func orientOf(_ i: Int) -> Int { i < orientChars.count ? Int(String(orientChars[i])) ?? 0 : 0 }
    func inImmich(_ i: Int) -> Bool { i < immichChars.count && immichChars[i] == "1" }
    func buffered(_ id: String) -> Bool { fetchStates[id] == "ready" }
    func failed(_ id: String) -> Bool { fetchStates[id] == "failed" }

    // MARK: - focus scores
    //
    // The engine decides which frame won its burst; the client only renders the
    // verdict. That split is deliberate: the comparison needs EXIF capture
    // times to group bursts, and a raw score compared across different scenes
    // is meaningless (texture dominates focus), so there is nothing safe for
    // the client to compute on its own.

    /// True when this frame is the sharpest of its burst. False for frames in
    /// no burst, or in a burst the sweep hasn't finished measuring.
    func isFocusBest(_ i: Int) -> Bool {
        guard shots.indices.contains(i) else { return false }
        return focusBest.contains(shots[i].id)
    }

    func thumbURL(_ id: String, _ i: Int) -> URL? { api?.thumbURL(id, orient: orientOf(i)) }
    func imageURL(_ id: String) -> URL? { api?.imageURL(id) }
    /// What the viewer displays and buffers; the full frame is reserved for zoom.
    func previewURL(_ id: String) -> URL? { api?.previewURL(id, max: FullImageStore.previewMax) }
    func videoURL(_ id: String) -> URL? { api?.videoURL(id) }

    // MARK: - actions

    func select(_ i: Int) {
        cursor = i
        Task { await api?.setCursor(i) }
    }
    func hint(_ i: Int) { Task { await api?.setThumbHint(i) } }

    /// Buffer around the viewer cursor so a flick lands on a ready frame
    /// instead of a spinner. Two tiers (see FullImageStore): a few frames
    /// decoded in memory for the instant next/prev flick, and a much wider
    /// band of raw JPEGs pulled onto disk so swiping a burst never waits on
    /// the network. Both are ahead-biased — culling runs forwards. Photos
    /// only; videos stream through mpv, not /api/image.
    func prefetchViewer(around i: Int) {
        guard let api else { return }
        // near tier first so it claims its lane before the wide sweep queues
        for j in window(i, FullImageStore.decodeAhead, FullImageStore.decodeBehind) {
            FullImageStore.shared.prefetch(api.previewURL(shots[j].id, max: FullImageStore.previewMax))
        }
        for j in window(i, FullImageStore.warmAhead, FullImageStore.warmBehind) {
            FullImageStore.shared.warm(api.previewURL(shots[j].id, max: FullImageStore.previewMax))
        }
        // Zoomed in, the viewer upgrades each shot to its original frame — so
        // warm the neighbours' originals too, or stepping through a burst at
        // one crop waits on a ~12 MB fetch at every step. Unzoomed browsing
        // never pays for this.
        if viewerZoomed {
            for j in window(i, FullImageStore.fullAhead, FullImageStore.fullBehind) {
                FullImageStore.shared.warm(api.imageURL(shots[j].id))
            }
        }
    }

    /// Photo indices around `i`, nearest-first so the frames you'll reach
    /// soonest are requested first.
    private func window(_ i: Int, _ ahead: Int, _ behind: Int) -> [Int] {
        var out: [Int] = []
        for d in 1...max(ahead, behind) {
            for j in [i + d, i - d] where shots.indices.contains(j) {
                guard shots[j].kind != "video" else { continue }
                if j > i && d <= ahead { out.append(j) }
                if j < i && d <= behind { out.append(j) }
            }
        }
        return out
    }

    func openViewer(_ i: Int) {
        select(i)
        viewerIndex = i
        viewerZoom = 1 // fresh viewing session starts unzoomed
        viewerPan = .zero
        setViewerZoomed(false)
        showViewer = true
    }

    func decide(_ shot: Shot, _ d: String) {
        let current = decisions[shot.id] ?? ""
        let next = current == d ? "" : d
        decisions[shot.id] = next
        editedDecisions()
        Task { await api?.decide(shot.id, next) }
    }

    func setDecision(_ shot: Shot, _ d: String) {
        decisions[shot.id] = d
        editedDecisions()
        Task { await api?.decide(shot.id, d) }
    }

    /// Clears every keep on the card. Returns the shots cleared, for an undo,
    /// or nil when the engine did not do it.
    func clearKeeps() async -> [String]? {
        guard let api, let r = await api.clearKeeps(), let ids = r.cleared else { return nil }
        for id in ids { decisions[id] = nil }
        editedDecisions()
        counts = r.counts
        return ids
    }

    /// Puts back the keeps a clearKeeps removed.
    func restoreKeeps(_ ids: [String]) async -> Bool {
        guard let api, let r = await api.setDecisions(ids, "keep") else { return false }
        for id in ids { decisions[id] = "keep" }
        editedDecisions()
        counts = r.counts
        return true
    }

    func retry(_ id: String) { Task { await api?.retryShot(id) } }
    func loadVideo(_ id: String) { Task { await api?.loadVideo(id) } }
    /// Fold a client-side event into the engine log — the one place the
    /// in-app diagnostics and the pulled engine.log both show.
    func logEvent(_ msg: String) { Task { await api?.logEvent(msg) } }
    /// What the next import would send, and what it is holding back.
    @Published private(set) var pendingImport: PendingImport?

    func startImport(dest: String, album: String, reimport: Bool = false) {
        importing = "importing…"
        Task { await api?.startImport(dest: dest, album: album, reimport: reimport) }
    }

    deinit { pollTask?.cancel(); posterTask?.cancel() }

    /// Client-side video posters, mirroring the Android build: the engine has
    /// no ffmpeg on mobile (status reports posters=false), so once the
    /// catalog is up a single serial sweep pulls each video's 8 MB head and
    /// extracts frame 0 locally (Posters). Transiently-deferred videos (busy
    /// camera link) are retried each pass; the loop ends when every video has
    /// a poster or a permanent failure marker.
    func startPosterSweepIfNeeded() {
        guard posterTask == nil, let api, !enginePosters, !shots.isEmpty else { return }
        let videos = shots.filter { $0.kind == "video" }
        guard !videos.isEmpty else { return }
        posterTask = Task.detached(priority: .utility) { [weak self] in
            // count what previous runs already cached
            let already = videos.filter { Posters.shared.cached($0) != nil }.count
            await MainActor.run { self?.posterCount = already }
            while !Task.isCancelled {
                var pending = 0
                for shot in videos {
                    if Task.isCancelled { return }
                    if Posters.shared.resolved(shot) { continue }
                    if await Posters.shared.load(api: api, shot: shot) != nil {
                        await MainActor.run { self?.posterCount += 1 }
                    } else if !Posters.shared.isFailed(shot) {
                        pending += 1
                    }
                }
                if pending == 0 { return }
                try? await Task.sleep(nanoseconds: 30_000_000_000)
            }
        }
    }

    // MARK: - grouping

    nonisolated static func group(_ shots: [Shot]) -> [MonthGroup] {
        var months: [MonthGroup] = []
        var curMonth = "\u{0}", curDay = "\u{0}"
        var monthDays: [DayGroup] = []
        var dayCells: [Int] = []
        var monthLabel = "", dayLabel = "", monthID = "", dayID = ""
        // Groups follow catalog order, so a day or month that comes round
        // again later (a camera clock reset, a second body's files) opens a
        // second group. Its id must still be unique: the timeline's diffable
        // snapshot aborts the app on a repeated section.
        var used: [String: Int] = [:]
        func unique(_ id: String) -> String {
            let n = used[id, default: 0]
            used[id] = n + 1
            return n == 0 ? id : "\(id)#\(n)"
        }

        func flushDay() {
            guard !dayCells.isEmpty else { return }
            monthDays.append(DayGroup(id: dayID, label: dayLabel, cells: dayCells))
            dayCells = []
        }
        func flushMonth() {
            flushDay()
            guard !monthDays.isEmpty else { return }
            months.append(MonthGroup(id: monthID, label: monthLabel, days: monthDays))
            monthDays = []
        }

        for (i, s) in shots.enumerated() {
            let date = s.date ?? ""
            let day = date.isEmpty ? s.folder : date
            let month = date.count >= 7 ? String(date.prefix(7)) : day
            if month != curMonth {
                flushMonth()
                curMonth = month; curDay = "\u{0}"
                monthID = unique(month); monthLabel = prettyMonth(month)
            }
            if day != curDay {
                flushDay()
                curDay = day
                dayID = unique("\(month)/\(day)"); dayLabel = prettyDay(day)
            }
            dayCells.append(i)
        }
        flushMonth()
        return months
    }

    private static let monthIn: DateFormatter = {
        let f = DateFormatter(); f.dateFormat = "yyyy-MM"; return f
    }()
    private static let dayIn: DateFormatter = {
        let f = DateFormatter(); f.dateFormat = "yyyy-MM-dd"; return f
    }()

    nonisolated static func prettyMonth(_ key: String) -> String {
        guard let d = monthIn.date(from: key) else { return key }
        let f = DateFormatter(); f.dateFormat = "MMMM yyyy"
        return f.string(from: d)
    }
    nonisolated static func prettyDay(_ key: String) -> String {
        guard let d = dayIn.date(from: key) else { return key }
        let f = DateFormatter(); f.dateFormat = "EEE d MMM yyyy"
        return f.string(from: d)
    }
}

struct GridView: View {
    @EnvironmentObject var engine: Engine
    @EnvironmentObject var store: SettingsStore
    @StateObject private var model = GridModel()
    @State private var showLog = false
    @State private var showImport = false
    @State private var showSettings = false
    @StateObject private var scrub = ScrubState()

    var body: some View {
        VStack(spacing: 0) {
            HeaderBar(model: model,
                      onImport: { showImport = true },
                      onLog: { showLog = true },
                      onSettings: { showSettings = true })
            if model.shots.isEmpty {
                Spacer()
                ProgressView("loading catalog…").tint(Color.amber)
                Spacer()
            } else {
                timeline
            }
        }
        .background(Color.appBG.ignoresSafeArea())
        .task {
            model.attach(base: engine.baseURL, key: engine.apiKey)
            await model.load()
            model.startPolling()
            let av = UserDefaults.standard.integer(forKey: "autoViewer")
            if av > 0 && av <= model.shots.count { model.openViewer(av - 1) }
            if DebugProbe.codecAuditRequested || DebugProbe.openVideoRequested {
                let videoIdx = model.shots.indices.filter { model.shots[$0].kind == "video" }
                let m = model
                Task {
                    // codec audit: profile_idc from hvcC byte 1 & 0x1F —
                    // 1 Main (4:2:0 8-bit), 2 Main10 (4:2:0 10-bit),
                    // 4 Rext (4:2:2). moov-only loads, no playback.
                    var byProfile: [Int: [Int]] = [:] // profile -> shot indices
                    if DebugProbe.codecAuditRequested {
                        for idx in videoIdx {
                            guard let url = m.videoURL(m.shots[idx].id) else { continue }
                            let asset = AVURLAsset(url: url)
                            var profile = -1
                            if let track = try? await asset.loadTracks(withMediaType: .video).first,
                               let fd = try? await track.load(.formatDescriptions).first,
                               let atoms = CMFormatDescriptionGetExtension(
                                   fd, extensionKey: kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms)
                                   as? [String: Any],
                               let hvcc = atoms["hvcC"] as? Data, hvcc.count > 1 {
                                profile = Int(hvcc[1] & 0x1F)
                            }
                            byProfile[profile, default: []].append(idx)
                        }
                        m.logEvent("codecAudit done: \(videoIdx.count) clips, profiles "
                                   + byProfile.map { "\($0.key): \($0.value.count)" }.sorted().joined(separator: ", "))
                    }
                    guard DebugProbe.openVideoRequested, !videoIdx.isEmpty else { return }
                    if DebugProbe.waitForCrawlRequested {
                        while !ICCTransport.shared.isCrawlComplete {
                            try? await Task.sleep(nanoseconds: 3_000_000_000)
                        }
                        m.logEvent("probe: crawl complete — camera idle, starting playback")
                        try? await Task.sleep(nanoseconds: 3_000_000_000)
                    }
                    // with audit data: play a couple of each profile so both
                    // 4:2:0 and 4:2:2 get an explicit hardware verdict;
                    // without: an even spread
                    var sample: [(String, Int)] = []
                    if byProfile.isEmpty {
                        let step = max(1, videoIdx.count / 6)
                        sample = stride(from: 0, to: videoIdx.count, by: step).prefix(6).map { ("?", videoIdx[$0]) }
                    } else {
                        for (profile, idxs) in byProfile.sorted(by: { $0.key < $1.key }) {
                            for idx in idxs.prefix(2) { sample.append(("p\(profile)", idx)) }
                        }
                    }
                    guard let first = sample.first else { return }
                    m.openViewer(first.1)
                    for (n, pick) in sample.enumerated() {
                        DebugProbe.trace("openVideo \(n + 1)/\(sample.count) [\(pick.0)] -> \(m.shots[pick.1].base)")
                        m.logEvent("probe: playing [\(pick.0)] \(m.shots[pick.1].base)")
                        m.viewerIndex = pick.1
                        try? await Task.sleep(nanoseconds: 18_000_000_000)
                    }
                    m.showViewer = false
                }
            }
            if UserDefaults.standard.bool(forKey: "autoImport") { showImport = true }
        }
        .fullScreenCover(isPresented: $model.showViewer) {
            ViewerView(model: model, index: $model.viewerIndex)
        }
        .sheet(isPresented: $showLog) { LogSheet(engine: engine) }
        .sheet(isPresented: $showImport) {
            ImportView(model: model, dest: engine.importDest, album: store.settings.album)
        }
        .sheet(isPresented: $showSettings) { SettingsView() }
    }

    private var timeline: some View {
        // scrubber overlays the grid's right edge, Android-style — it fades
        // in while scrolling instead of reserving a permanent column
        ZStack(alignment: .trailing) {
            TimelineCollection(model: model, scrub: scrub)
            TimelineScrubber(scrub: scrub)
        }
    }
}

struct HeaderBar: View {
    @ObservedObject var model: GridModel
    var onImport: () -> Void
    var onLog: () -> Void
    var onSettings: () -> Void

    var body: some View {
        HStack(spacing: DS.s3) {
            // connected-device identity chip (design: green dot + model/serial)
            if !model.cameraID.isEmpty {
                // "X-H2S · …3E21" — the full 30-hex serial keys the session;
                // the chip only needs to distinguish cameras at a glance
                let parts = model.cameraID.split(separator: " ", maxSplits: 1)
                let label = parts.count == 2 && parts[1].count > 6
                    ? "\(parts[0]) · …\(parts[1].suffix(4))"
                    : model.cameraID
                HStack(spacing: 6) {
                    Circle().fill(DS.keep).frame(width: 6, height: 6)
                    Text(label)
                        .font(DS.label(12))
                        .foregroundStyle(DS.text2)
                        .lineLimit(1)
                }
                .padding(.horizontal, DS.s2).padding(.vertical, 5)
                .background(DS.tile, in: RoundedRectangle(cornerRadius: DS.rControl))
            }

            Button(action: onLog) {
                VStack(alignment: .leading, spacing: 1) {
                    HStack(spacing: DS.s2) {
                        Text("K \(model.counts["keep"] ?? 0)").foregroundStyle(DS.keep)
                        Text("R \(model.counts["reject"] ?? 0)").foregroundStyle(DS.reject)
                        Text("U \(model.counts["undecided"] ?? 0)").foregroundStyle(DS.text2)
                    }
                    .font(DS.label(13))
                    Text("th \(min(model.haveThumbs + model.posterCount, model.shots.count))/\(model.shots.count) · ex \(model.exifKnown)/\(model.exifTotal)")
                        .font(DS.micro(10))
                        .foregroundStyle(DS.text3)
                }
            }
            .buttonStyle(.plain)

            if model.sick {
                Text("CAMERA SICK")
                    .font(DS.micro(10))
                    .foregroundStyle(DS.bg)
                    .padding(.horizontal, DS.s2).padding(.vertical, 3)
                    .background(DS.amber, in: RoundedRectangle(cornerRadius: DS.rTile))
            }

            Spacer()

            if !model.importing.isEmpty {
                Text(model.importing).font(DS.micro()).foregroundStyle(DS.amber)
            }
            Button(action: onSettings) { Image(systemName: "gearshape") }
                .foregroundStyle(DS.text2)
            Button(action: onImport) {
                Text("IMPORT · I").font(DS.label(13)).foregroundStyle(DS.bg)
                    .padding(.horizontal, DS.s3).padding(.vertical, 7)
                    .background(DS.amber, in: RoundedRectangle(cornerRadius: DS.rControl))
            }
            .buttonStyle(.plain)
        }
        .padding(.horizontal, DS.s3)
        .padding(.vertical, DS.s2)
        .background(DS.bg)
        .overlay(alignment: .bottom) { DS.line.frame(height: 1) }
    }
}

