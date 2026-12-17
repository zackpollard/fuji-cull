import AVKit
import SwiftUI

// ViewerView is the full-screen culling surface: swipe between frames, pinch to
// zoom, KEEP/REJECT with auto-advance. Paging updates the engine cursor so the
// prefetch window follows. Mirrors the Android/web viewer against the same API.
struct ViewerView: View {
    @ObservedObject var model: GridModel
    @Binding var index: Int
    @Environment(\.dismiss) private var dismiss
    @State private var showKeymap = false
    // Off by default: photos cut instantly between frames so a burst can be
    // blink-compared in place. The slide made spotting what moved harder.
    @AppStorage("viewerAnimations") private var animate = false
    // Focus peaking: same storage the settings toggle writes, so the viewer
    // button and the setting are one state rather than two that drift.
    @AppStorage("focusPeaking") private var peaking = false

    private var shot: Shot? { model.shots.indices.contains(index) ? model.shots[index] : nil }
    private var decision: String { shot.flatMap { model.decisions[$0.id] } ?? "" }

    var body: some View {
        ZStack {
            Color.black.ignoresSafeArea()

            // UIPageViewController pager (PagerView): natively virtualized —
            // the previous windowed TabView mutated its page set while a
            // swipe settled and stranded the pager halfway between pages.
            PagerView(model: model, index: $index)
                .ignoresSafeArea()

            VStack(spacing: 0) {
                topBar
                decisionChip.padding(.top, DS.s2)
                Spacer()
                Filmstrip(model: model, index: $index)
                bottomBar
            }

            if showKeymap {
                keymapHUD
                    .onTapGesture { showKeymap = false }
            }
        }
        .statusBarHidden()
        .onChange(of: index) { i in
            model.select(i)
            model.prefetchViewer(around: i) // warm neighbours so the next flick is instant
        }
        .onAppear { model.prefetchViewer(around: index) }
        // Zooming in on a shot you're already on opens the full-frame window
        // (see prefetchViewer) — warm it then, not at the next step.
        .onChange(of: model.viewerZoomed) { _ in model.prefetchViewer(around: index) }
        .keyCommands { key in
            switch key {
            case "k", "w": decide("keep"); return true
            case "x", "s": decide("reject"); return true
            case "c", "e": decide("clear"); return true
            case "right", "enter", " ": advance(); return true
            case "left": if index > 0 { step { index -= 1 } }; return true
            case "f": togglePeaking(); return true
            case "?", "/": showKeymap.toggle(); return true
            case "esc":
                if showKeymap { showKeymap = false } else { dismiss() }
                return true
            default: return false
            }
        }
    }

    private func togglePeaking() {
        peaking.toggle()
        // Overlays are full-size bitmaps; don't hold them while hidden.
        if !peaking { FocusPeaking.flush() }
    }

    private var topBar: some View {
        HStack {
            Button { dismiss() } label: {
                Image(systemName: "xmark").font(.title3.weight(.semibold))
            }
            Spacer()
            if let shot {
                Text("\(shot.folder) / \(shot.base)")
                    .font(.system(.subheadline, design: .monospaced))
            }
            Spacer()
            // Only ever shown for the winner of a burst: the engine compares
            // frames captured within a couple of seconds of each other, never
            // across scenes, so this is a claim we can actually stand behind.
            if model.isFocusBest(index) {
                Text("SHARPEST OF BURST")
                    .font(DS.micro(11))
                    .foregroundStyle(DS.keep)
                    .padding(.horizontal, 6).padding(.vertical, 3)
                    .background(DS.surface.opacity(0.75))
                    .clipShape(RoundedRectangle(cornerRadius: DS.rTile))
            }
            Button { togglePeaking() } label: {
                Image(systemName: peaking ? "circle.grid.cross.fill" : "circle.grid.cross")
                    .font(.title3.weight(.semibold))
                    .foregroundStyle(peaking ? DS.amber : .white)
            }
            .accessibilityLabel("Focus peaking")
            Text("\(index + 1)/\(model.shots.count)")
                .font(.system(.subheadline, design: .monospaced))
                .foregroundStyle(.secondary)
        }
        .foregroundStyle(.white)
        .padding(.horizontal, 20)
        .padding(.top, 14)
        .background(LinearGradient(colors: [.black.opacity(0.6), .clear], startPoint: .top, endPoint: .bottom))
    }

    private var bottomBar: some View {
        // design: three-up full-width thumb targets, ≥54pt
        HStack(spacing: DS.s3) {
            decisionButton(title: "REJECT", system: "xmark.circle.fill",
                           tint: DS.reject, active: decision == "reject") { decide("reject") }
            decisionButton(title: "CLEAR", system: "circle.slash",
                           tint: DS.text2, active: decision == "") { decide("clear") }
            decisionButton(title: "KEEP", system: "checkmark.circle.fill",
                           tint: DS.keep, active: decision == "keep") { decide("keep") }
        }
        .padding(.horizontal, DS.s4)
        .padding(.vertical, DS.s3)
        .frame(maxWidth: .infinity)
        .background(LinearGradient(colors: [.clear, DS.bg.opacity(0.85)], startPoint: .top, endPoint: .bottom))
    }

    private func decisionButton(title: String, system: String, tint: Color, active: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack(spacing: DS.s2) {
                Image(systemName: system).font(.system(size: 20))
                Text(title).font(DS.label(13))
            }
            .foregroundStyle(active ? DS.bg : tint)
            .frame(maxWidth: .infinity, minHeight: 54)
            .background(active ? tint : DS.surface, in: RoundedRectangle(cornerRadius: DS.rControl))
            .overlay(RoundedRectangle(cornerRadius: DS.rControl).strokeBorder(active ? .clear : DS.line))
        }
        .buttonStyle(.plain)
    }

    /// Decision chip on the stage, top-center — color AND text, never
    /// color-only.
    private var decisionChip: some View {
        let (label, tint): (String, Color) =
            decision == "keep" ? ("KEEP", DS.keep)
            : decision == "reject" ? ("REJECT", DS.reject)
            : ("UNDECIDED", DS.text3)
        return Text(label)
            .font(DS.label(12))
            .foregroundStyle(decision.isEmpty ? DS.text2 : DS.bg)
            .padding(.horizontal, DS.s3).padding(.vertical, 5)
            .background(decision.isEmpty ? DS.surface : tint,
                        in: RoundedRectangle(cornerRadius: DS.rControl))
    }

    /// The keymap HUD (design: `?` toggles; one look at the whole model).
    private var keymapHUD: some View {
        let rows: [(String, String)] = [
            ("← → ↑ ↓", "navigate"), ("W / K", "keep (advances)"),
            ("S / X", "reject (advances)"), ("E / C", "clear"),
            ("G", "next undecided"), ("Z", "zoom 1:1"),
            ("L", "pull full video"), ("Enter", "open viewer"),
            ("Esc", "back"), ("?", "this keymap"),
        ]
        return VStack(alignment: .leading, spacing: DS.s2) {
            Text("KEYMAP").font(DS.title(14)).foregroundStyle(DS.amber)
            ForEach(rows, id: \.0) { r in
                HStack {
                    Text(r.0).font(DS.label(13)).foregroundStyle(DS.text)
                        .frame(width: 110, alignment: .leading)
                    Text(r.1).font(DS.body(13)).foregroundStyle(DS.text2)
                }
            }
        }
        .padding(DS.s5)
        .background(DS.surface, in: RoundedRectangle(cornerRadius: DS.rSheet))
        .overlay(RoundedRectangle(cornerRadius: DS.rSheet).strokeBorder(DS.line))
    }

    private func decide(_ d: String) {
        guard let shot else { return }
        model.setDecision(shot, d == "clear" ? "" : d)
        if d != "clear" { advance() }
    }

    private func advance() {
        if index < model.shots.count - 1 { step { index += 1 } }
    }

    /// Apply an index move, animating the surrounding chrome only when the
    /// viewer-animation preference is on. The page transition itself is driven
    /// by PagerView, which reads the same preference.
    private func step(_ change: () -> Void) {
        if animate { withAnimation { change() } } else { change() }
    }
}

// VideoFrame plays a clip straight off the camera via the engine's /api/video
// range server, through libmpv (MpvPlayerView) — AVPlayer could not sustain
// this card's footage: it froze Rext (4:2:2 10-bit) clips seconds in with a
// full buffer and starved everything else in a 64 KB-per-request crawl, the
// same class of platform-player failure that pushed Android onto libmpv.
struct VideoFrame: View {
    @ObservedObject var model: GridModel
    let shot: Shot
    let active: Bool

    @State private var decoderToast = false

    var body: some View {
        ZStack {
            Color.black
            if active {
                MpvPlayerView(model: model, shot: shot)
            } else {
                ProgressView().tint(.white)
            }
            if decoderToast {
                Text("SWITCHING DECODER · SOFTWARE")
                    .font(DS.label(12))
                    .foregroundStyle(DS.bg)
                    .padding(.horizontal, DS.s3).padding(.vertical, 6)
                    .background(DS.amber, in: RoundedRectangle(cornerRadius: DS.rControl))
                    .transition(.opacity)
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: MpvPlayerView.decoderSwitched)) { _ in
            guard active else { return }
            withAnimation(DS.easing) { decoderToast = true }
            Task {
                try? await Task.sleep(nanoseconds: 2_500_000_000)
                withAnimation(DS.easing) { decoderToast = false }
            }
        }
    }
}

// Filmstrip is the horizontal thumbnail strip under the frame: current one
// highlighted, decisions marked, tap to jump; auto-scrolls to the cursor.
//
// Windowed (±25 shots), like every other 24k surface in this app: a
// full-catalog LazyHStack rebuilt a 24k array per render — and LazyHStack is
// greedy on its cross axis, so the strip filled all the height the layout
// offered and floated its tiles at mid-screen. A fixed height belts the
// braces.
struct Filmstrip: View {
    @ObservedObject var model: GridModel
    @Binding var index: Int

    private var window: [Int] {
        guard !model.shots.isEmpty else { return [] }
        let lo = max(0, index - 25), hi = min(model.shots.count - 1, index + 25)
        return Array(lo...hi)
    }

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 3) {
                    ForEach(window, id: \.self) { i in
                        let s = model.shots[i]
                        let decision = model.decisions[s.id] ?? ""
                        // videos use the client-side poster (the engine never
                        // has a thumb for them on mobile)
                        let poster = s.kind == "video" ? Posters.shared.cached(s) : nil
                        ZStack {
                            if let poster {
                                ThumbView(url: poster, cacheKey: "\(s.id):poster", ready: true)
                            } else if let url = model.thumbURL(s.id, i) {
                                ThumbView(url: url, cacheKey: "\(s.id):\(model.orientOf(i))", ready: model.thumbReady(i),
                                          exifOrient: model.orientOf(i))
                            } else {
                                Color.white.opacity(0.05)
                            }
                        }
                        .frame(width: 64, height: 44)
                        .clipped()
                        // The bar belongs to the tile, not the thumbnail: a
                        // scaled-to-fill portrait thumb lays out taller than
                        // the tile, so a bottom-aligned sibling inside the
                        // stack sits below the clip and vanishes. Overlaying
                        // the sized frame pins it to the tile's own edge.
                        .overlay(alignment: .bottom) {
                            if decision == "keep" || decision == "reject" {
                                Rectangle()
                                    .fill(decision == "keep" ? Color(red: 0.22, green: 0.84, blue: 0.48) : Color(red: 1.0, green: 0.35, blue: 0.24))
                                    .frame(height: 3)
                            }
                        }
                        .overlay(Rectangle().stroke(i == index ? Color(red: 1.0, green: 0.70, blue: 0.18) : .clear, lineWidth: 2))
                        .id(i)
                        .onTapGesture { withAnimation { index = i } }
                    }
                }
                .padding(.horizontal, 8)
                .padding(.vertical, 6)
            }
            .frame(height: 56)
            .background(DS.surface.opacity(0.92))
            .onChange(of: index) { i in withAnimation { proxy.scrollTo(i, anchor: .center) } }
            .onAppear { proxy.scrollTo(index, anchor: .center) }
        }
    }
}

// ZoomableImage loads a full frame from /api/image (the engine demand-fetches
// and blocks until ready) and supports pinch-zoom, pan, and double-tap.
//
// Pan matters here because the frame lives inside a UIPageViewController that
// owns horizontal drags. At 1x we WANT that: a swipe pages to the next shot.
// Zoomed in, a drag must pan the crop instead — so the pan gesture is only
// armed above 1x (`including:` mask), and the model's `viewerZoomed` flag tells
// the pager to stop scrolling. The only way to the next shot while zoomed is a
// timeline tap or KEEP/REJECT — the same rule the desktop and Android use.
struct ZoomableImage: View {
    /// Screen-sized copy — what's shown while browsing, and what the buffer
    /// is built from.
    let url: URL?
    /// The original frame, loaded only once you zoom in, so critical-focus
    /// checks look at real pixels rather than a downscale.
    let fullURL: URL?
    // holds the shared zoom + pan so advancing to the next shot keeps both —
    // the desktop comparison workflow ("same crop, next frame") on touch
    var model: GridModel? = nil
    @AppStorage("focusPeaking") private var peaking = false
    @State private var image: UIImage?
    @State private var loadFailed = false
    @State private var showingFull = false
    @State private var scale: CGFloat = 1
    @State private var offset: CGSize = .zero
    @GestureState private var pinch: CGFloat = 1
    @GestureState private var drag: CGSize = .zero

    /// Zoom past this and the preview's pixels would start to show, so the
    /// original is fetched.
    private static let fullResAt: CGFloat = 1.2

    init(url: URL?, fullURL: URL? = nil, model: GridModel? = nil) {
        self.url = url
        self.fullURL = fullURL
        self.model = model
        // Seed the image synchronously from the decoded cache so a page the
        // pager just created renders it on frame ONE — no black flash while an
        // async load runs. Misses (first view of a shot) fall back to load().
        _image = State(initialValue: url.flatMap { FullImageStore.shared.image(for: $0) })
    }

    var body: some View {
        GeometryReader { geo in
            let imgSize = image?.size ?? .zero
            ZStack {
                if let image {
                    Image(uiImage: image)
                        .resizable()
                        .scaledToFit()
                        .scaleEffect(scale * pinch)
                        .offset(liveOffset(geo.size, imgSize))
                    // Focus peaking rides the SAME geometry modifiers as the
                    // frame, so the edges stay registered to the pixels under
                    // any zoom or pan. Built from whatever is displayed: the
                    // preview at 1x, the original once zoomed.
                    if peaking, let peak = peakOverlay(for: image) {
                        Image(uiImage: peak)
                            .resizable()
                            .scaledToFit()
                            .scaleEffect(scale * pinch)
                            .offset(liveOffset(geo.size, imgSize))
                            .allowsHitTesting(false)
                    }
                } else if loadFailed {
                    Image(systemName: "exclamationmark.triangle")
                        .font(.system(size: 40)).foregroundStyle(.orange)
                } else {
                    ProgressView().tint(.white)
                }
            }
            .frame(width: geo.size.width, height: geo.size.height)
            .contentShape(Rectangle())
            .clipped()
            .gesture(magnify(geo.size, imgSize))
            // pan is inert at 1x (mask → .subviews) so the pager keeps the
            // swipe; armed only once zoomed, where the pager is scroll-locked
            .simultaneousGesture(pan(geo.size, imgSize),
                                 including: scale > 1.01 ? .all : .subviews)
            .onTapGesture(count: 2) { toggleZoom(geo.size, imgSize) }
        }
        .task(id: url) { await load() }
    }

    // MARK: geometry

    /// The image's on-screen size at scale 1 (aspect-fit into the container).
    private func fitted(_ container: CGSize, _ img: CGSize) -> CGSize {
        guard img.width > 0, img.height > 0 else { return container }
        let r = min(container.width / img.width, container.height / img.height)
        return CGSize(width: img.width * r, height: img.height * r)
    }

    /// How far the frame can travel from center before an edge shows, per axis.
    private func maxOffset(_ s: CGFloat, _ container: CGSize, _ img: CGSize) -> CGSize {
        let f = fitted(container, img)
        return CGSize(width: max(0, (f.width * s - container.width) / 2),
                      height: max(0, (f.height * s - container.height) / 2))
    }

    private func clamped(_ o: CGSize, _ m: CGSize) -> CGSize {
        CGSize(width: min(max(o.width, -m.width), m.width),
               height: min(max(o.height, -m.height), m.height))
    }

    /// Committed offset plus the in-flight drag, clamped to the frame edges.
    private func liveOffset(_ container: CGSize, _ img: CGSize) -> CGSize {
        let m = maxOffset(scale, container, img)
        return clamped(CGSize(width: offset.width + drag.width,
                              height: offset.height + drag.height), m)
    }

    // MARK: gestures

    private func magnify(_ container: CGSize, _ img: CGSize) -> some Gesture {
        MagnificationGesture()
            .updating($pinch) { v, s, _ in s = v }
            .onEnded { v in
                scale = min(max(scale * v, 1), 5)
                offset = clamped(offset, maxOffset(scale, container, img))
                commit()
            }
    }

    private func pan(_ container: CGSize, _ img: CGSize) -> some Gesture {
        DragGesture()
            .updating($drag) { v, s, _ in s = v.translation }
            .onEnded { v in
                let moved = CGSize(width: offset.width + v.translation.width,
                                   height: offset.height + v.translation.height)
                offset = clamped(moved, maxOffset(scale, container, img))
                commit()
            }
    }

    private func toggleZoom(_ container: CGSize, _ img: CGSize) {
        withAnimation(DS.easing) {
            if scale > 1.01 { scale = 1; offset = .zero } else { scale = 2.5 }
        }
        commit()
    }

    /// Push zoom + pan back to the model so the next shot inherits them, and
    /// flip the coarse zoomed flag that gates the pager's scroll.
    private func commit() {
        model?.viewerZoom = scale
        model?.viewerPan = offset
        model?.setViewerZoomed(scale > 1.01)
        ensureFullRes()
        dropFullRes()
    }

    /// Back at fit, the preview already has every pixel the screen can show.
    /// Swap it back in and the original (~104 MB decoded) stays only in the
    /// store's small originals cache, where the next zoom finds it, instead of
    /// pinned to this page for as long as the pager keeps the page alive.
    private func dropFullRes() {
        guard scale <= 1.01, showingFull, let url,
              let preview = FullImageStore.shared.image(for: url) else { return }
        showingFull = false
        image = preview
    }

    /// The peaking overlay for the frame on screen. FocusPeaking keys it by
    /// the image's pixel size as well, so zooming rebuilds it against the
    /// original's sharper pixels instead of reusing the preview's edges.
    private func peakOverlay(for img: UIImage) -> UIImage? {
        guard let url else { return nil }
        return FocusPeaking.overlay(for: img, key: url.absoluteString)
    }

    /// Once zoomed in, quietly upgrade the displayed preview to the original
    /// frame. The swap keeps zoom and pan, so it reads as the image sharpening
    /// rather than anything reloading.
    private func ensureFullRes() {
        guard scale > Self.fullResAt, !showingFull, let fullURL else { return }
        showingFull = true
        Task {
            if let full = await FullImageStore.shared.load(fullURL) {
                if showingFull { image = full } // unless zoomed back out meanwhile
            } else {
                showingFull = false // let a later zoom retry
            }
        }
    }

    private func load() async {
        // inherit the shared zoom + pan instead of resetting: paging to the
        // next shot keeps the crop you were comparing at
        scale = model?.viewerZoom ?? 1
        offset = model?.viewerPan ?? .zero
        model?.setViewerZoomed(scale > 1.01)
        // already have it (seeded from cache at init, or a prior load) — don't
        // clear to nil first, which would reintroduce the black flash
        if image == nil, let url, let cached = FullImageStore.shared.image(for: url) {
            image = cached
        }
        if image != nil {
            // paged in already zoomed (timeline tap / KEEP while zoomed) —
            // that inherited zoom still wants real pixels
            ensureFullRes()
            return
        }
        loadFailed = false
        // Through the store, so this shares the full-image session's disk
        // cache: a frame the far tier already pulled decodes without a
        // round-trip, and the result lands in the decoded cache for the flick
        // back.
        guard let url, let ready = await FullImageStore.shared.load(url) else {
            loadFailed = true
            return
        }
        image = ready
        ensureFullRes()
    }
}
