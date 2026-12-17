package pro.zackpollard.fujicull

import android.util.Log
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.gestures.calculateCentroid
import androidx.compose.foundation.gestures.calculatePan
import androidx.compose.foundation.gestures.calculateZoom
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.itemsIndexed as listItemsIndexed
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.gestures.detectVerticalDragGestures
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.lazy.grid.GridCells
import androidx.compose.foundation.lazy.grid.GridItemSpan
import androidx.compose.foundation.lazy.grid.LazyVerticalGrid
import androidx.compose.foundation.lazy.grid.items
import androidx.compose.foundation.lazy.grid.rememberLazyGridState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.IntOffset
import androidx.compose.foundation.pager.HorizontalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.darkColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.isSpecified
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.PointerEventPass
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalContext
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.repeatOnLifecycle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.activity.compose.BackHandler
import androidx.compose.ui.window.Dialog
import coil.compose.AsyncImage
import coil.compose.SubcomposeAsyncImage
import coil.request.ImageRequest
import java.io.File
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject

internal val Keep = Color(0xFF38D67A)
internal val Reject = Color(0xFFFF5A3D)
internal val Amber = Color(0xFFFFB32E)
internal val Panel = Color(0xFF1C1F1A)   // design: surface
internal val Tile = Color(0xFF161815)
internal val Line = Color(0xFF30352C)
internal val Buffered = Color(0xFF4EA6FF)
internal val Immich = Color(0xFF57C9C1)
internal val Dim = Color(0xFF9DA093)
internal val Muted = Color(0xFF6B6E62)   // pending: not started, not stalled

/**
 * Reports poll failures once, not every tick.
 *
 * These loops used to swallow everything into `catch (_: Throwable) {}`, so an
 * engine error was indistinguishable from a grid that had simply stopped
 * moving — and the server did not log it either, so nothing anywhere said why.
 * They run every 600ms, hence reporting the first of each distinct failure and
 * then staying quiet until it changes or clears.
 */
private class PollReporter(private val api: Api, private val scope: CoroutineScope) {
    private var key = ""
    private var count = 0
    private var at = 0L

    fun failed(what: String, t: Throwable) {
        count++
        val k = "$what: ${t.message ?: t::class.simpleName}"
        val now = System.currentTimeMillis()
        if (k == key && now - at < 30_000) return
        key = k
        at = now
        val msg = "poll $k — $count failure(s) so far"
        Log.w("fujicull", msg)
        scope.launch { api.logEvent(msg) }
    }

    fun ok() {
        if (key.isEmpty()) return
        val msg = "poll: recovered after $count failure(s)"
        key = ""
        count = 0
        Log.i("fujicull", msg)
        scope.launch { api.logEvent(msg) }
    }
}

@Composable
fun CullApp(
    service: EngineService?,
    usbDiag: String,
    resumeTick: Int,
    epoch: Int,
    importDest: String,
    settings: Settings,
    onSaveSettings: (Settings) -> Unit,
    onAlbumUsed: (String) -> Unit,
    onRescan: () -> Unit,
) {
    MaterialTheme(colorScheme = darkColorScheme(primary = Amber, surface = Panel)) {
        // epoch changes on engine restart (settings save): rebuild everything
        key(epoch) {
            val engine = service?.engine
            val remoteUrl = settings.remoteUrl.trim()
            val remote = remoteUrl.isNotEmpty()
            var ready by remember { mutableStateOf(false) }
            var status by remember { mutableStateOf(if (remote) "connecting…" else "starting engine…") }
            var logTail by remember { mutableStateOf("") }
            var showSettings by remember { mutableStateOf(false) }

            val lifecycle = LocalLifecycleOwner.current.lifecycle
            LaunchedEffect(engine, remote) {
                // only while the activity is started: a remote host's health
                // check otherwise ran every 1.5s for as long as the process
                // lived, screen off included. Back in front it checks at once.
                lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
                    while (true) {
                        try {
                            if (remote) {
                                // thin client of a camera host on the LAN
                                val h = Api(remoteUrl, settings.remoteKey).health()
                                if (h == null) {
                                    ready = false
                                    status = "reconnecting to $remoteUrl…"
                                } else {
                                    ready = h.optBoolean("ready")
                                    status = if (ready) "connected · $remoteUrl" else "host: indexing the card…"
                                }
                            } else {
                                val err = service?.startError
                                val e = service?.engine
                                if (err != null) {
                                    status = "engine failed: " + err
                                } else if (e != null) {
                                    // gomobile calls off the main thread
                                    val snap = withContext(Dispatchers.Default) {
                                        val r = e.ready()
                                        Triple(r, if (r) "ready" else e.discoveryStatus(), e.recentLog())
                                    }
                                    ready = snap.first
                                    status = snap.second
                                    logTail = snap.third
                                }
                            }
                        } catch (t: Throwable) {
                            status = "engine: ${t.message}"
                        }
                        // keep polling remotely to notice reconnects; stop once a
                        // local engine is ready
                        if (ready && !remote) break
                        delay(if (remote) 1500 else 700)
                    }
                }
            }

            var showLog by remember { mutableStateOf(false) }
            when {
                showLog -> LogScreen(
                    fullLog = { service?.engine?.fullLog() ?: "engine not running" },
                    onClose = { showLog = false },
                )
                showSettings -> SettingsScreen(
                    settings,
                    onSave = { onSaveSettings(it); showSettings = false },
                    onClose = { showSettings = false },
                    onLog = { showLog = true },
                    onRescan = { onRescan(); showSettings = false },
                )
                !ready || (!remote && engine == null) ->
                    ConnectScreen(
                        status, usbDiag, logTail,
                        onSettings = { showSettings = true },
                        onLog = { showLog = true },
                    )
                else -> {
                    // a fresh Api per recomposition would defeat Compose
                    // skipping for every composable that receives it
                    val api = remember(engine, remoteUrl) {
                        if (remote) Api(remoteUrl, settings.remoteKey) else Api(engine!!.port())
                    }
                    CullScreen(
                        api, importDest, resumeTick, settings,
                        onSettings = { showSettings = true },
                        onAlbumUsed = onAlbumUsed,
                        onLog = { showLog = true },
                    )
                }
            }
        }
    }
}

@Composable
private fun ConnectScreen(
    status: String, usbDiag: String = "", logTail: String = "",
    onSettings: (() -> Unit)? = null, onLog: (() -> Unit)? = null,
) {
    Column(
        // background first so it fills behind the bars; content stays clear
        // of the status bar, gesture areas and camera cutouts
        Modifier.fillMaxSize().background(Color(0xFF0B0C0B)).safeDrawingPadding().padding(16.dp),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        CircularProgressIndicator(color = Amber)
        Text(
            status,
            color = Dim,
            style = MaterialTheme.typography.bodyMedium,
            modifier = Modifier.padding(24.dp),
            textAlign = TextAlign.Center,
        )
        Text(
            "set the camera to USB card-reader mode, plug it in, then in the\n" +
                "USB notification set “USB controlled by: connected device”",
            color = Dim,
            style = MaterialTheme.typography.bodySmall,
            textAlign = TextAlign.Center,
        )
        if (usbDiag.isNotEmpty()) {
            Text(
                usbDiag,
                color = Amber,
                style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(top = 20.dp),
                textAlign = TextAlign.Center,
            )
        }
        Row(Modifier.padding(top = 20.dp)) {
            if (onSettings != null) {
                Text(
                    "settings", color = Dim,
                    style = MaterialTheme.typography.bodySmall,
                    modifier = Modifier.clickable(onClick = onSettings).padding(8.dp),
                )
            }
            if (onLog != null) {
                Text(
                    "log", color = Dim,
                    style = MaterialTheme.typography.bodySmall,
                    modifier = Modifier.clickable(onClick = onLog).padding(8.dp),
                )
            }
        }
        if (logTail.isNotEmpty()) {
            Text(
                logTail,
                color = Color(0xFF565A54),
                fontFamily = FontFamily.Monospace,
                fontSize = 9.sp,
                lineHeight = 13.sp,
                modifier = Modifier.padding(top = 12.dp).fillMaxWidth()
                    .then(if (onLog != null) Modifier.clickable(onClick = onLog) else Modifier),
            )
        }
    }
}

@Composable
private fun LogScreen(fullLog: () -> String, onClose: () -> Unit) {
    BackHandler { onClose() }
    var text by remember { mutableStateOf(fullLog()) }
    val scroll = rememberScrollState()
    val context = LocalContext.current

    LaunchedEffect(Unit) {
        while (true) {
            val atBottom = scroll.value >= scroll.maxValue - 40
            text = withContext(Dispatchers.Default) { fullLog() }
            if (atBottom) {
                // follow the tail unless the user scrolled up to read
                kotlinx.coroutines.yield()
                scroll.scrollTo(scroll.maxValue)
            }
            delay(2000)
        }
    }

    Column(Modifier.fillMaxSize().background(Color(0xFF0B0C0B)).safeDrawingPadding()) {
        Row(
            Modifier.fillMaxWidth().background(Panel).padding(8.dp),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text("‹ back", color = Amber, modifier = Modifier.clickable(onClick = onClose).padding(8.dp))
            Text("engine log", color = Color.White)
            Text(
                "share", color = Amber,
                modifier = Modifier.clickable {
                    // share the persisted file(s): complete history even when
                    // a disconnect spams the in-memory ring past its capacity
                    val dir = File(context.filesDir, "data")
                    val logs = listOf(File(dir, "engine.log.old"), File(dir, "engine.log"))
                        .filter { it.exists() && it.length() > 0 }
                    val send = if (logs.isNotEmpty()) {
                        val uris = ArrayList(logs.map {
                            androidx.core.content.FileProvider.getUriForFile(
                                context, "pro.zackpollard.fujicull.files", it,
                            )
                        })
                        android.content.Intent(android.content.Intent.ACTION_SEND_MULTIPLE)
                            .setType("text/plain")
                            .putExtra(android.content.Intent.EXTRA_SUBJECT, "fuji-cull engine log")
                            .putParcelableArrayListExtra(android.content.Intent.EXTRA_STREAM, uris)
                            .addFlags(android.content.Intent.FLAG_GRANT_READ_URI_PERMISSION)
                    } else {
                        android.content.Intent(android.content.Intent.ACTION_SEND)
                            .setType("text/plain")
                            .putExtra(android.content.Intent.EXTRA_TEXT, fullLog())
                    }
                    context.startActivity(android.content.Intent.createChooser(send, "share log"))
                }.padding(8.dp),
            )
        }
        Text(
            text,
            color = Color(0xFF9BA097),
            fontFamily = FontFamily.Monospace,
            fontSize = 10.sp,
            lineHeight = 14.sp,
            modifier = Modifier.fillMaxSize().verticalScroll(scroll).padding(10.dp),
        )
    }
}

@Composable
private fun SettingsScreen(
    initial: Settings, onSave: (Settings) -> Unit, onClose: () -> Unit,
    onLog: (() -> Unit)? = null, onRescan: (() -> Unit)? = null,
) {
    BackHandler { onClose() }
    var url by remember { mutableStateOf(initial.url) }
    var apiKey by remember { mutableStateOf(initial.key) }
    var stack by remember { mutableStateOf(initial.stack) }
    var syncUrl by remember { mutableStateOf(initial.syncUrl) }
    var syncKey by remember { mutableStateOf(initial.syncKey) }
    var remoteUrl by remember { mutableStateOf(initial.remoteUrl) }
    var remoteKey by remember { mutableStateOf(initial.remoteKey) }

    Column(
        Modifier.fillMaxSize().background(Color(0xFF0B0C0B)).safeDrawingPadding()
            .verticalScroll(rememberScrollState()).padding(20.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        Text("settings", color = Amber, style = MaterialTheme.typography.titleLarge)
        Text(
            "saving restarts the engine (camera connection survives)",
            color = Dim, style = MaterialTheme.typography.bodySmall,
        )
        OutlinedTextField(
            value = url, onValueChange = { url = it },
            label = { Text("immich server url") },
            placeholder = { Text("https://immich.example.com") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = apiKey, onValueChange = { apiKey = it },
            label = { Text("immich api key") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        Row(verticalAlignment = Alignment.CenterVertically) {
            Switch(checked = stack, onCheckedChange = { stack = it })
            Text(
                "stack RAF+JPG pairs in Immich after upload",
                color = Color.White, modifier = Modifier.padding(start = 10.dp),
            )
        }
        Text("cross-device sync", color = Amber, style = MaterialTheme.typography.titleMedium)
        Text(
            "sync keep/reject across devices via your self-hosted fuji-sync server; leave empty to disable",
            color = Dim, style = MaterialTheme.typography.bodySmall,
        )
        OutlinedTextField(
            value = syncUrl, onValueChange = { syncUrl = it },
            label = { Text("sync server url") },
            placeholder = { Text("https://sync.example.com") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = syncKey, onValueChange = { syncKey = it },
            label = { Text("sync api key") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        Text("camera source", color = Amber, style = MaterialTheme.typography.titleMedium)
        Text(
            "leave empty to use this phone's camera; set a URL to browse a camera plugged into another machine (that engine needs --engine-key)",
            color = Dim, style = MaterialTheme.typography.bodySmall,
        )
        OutlinedTextField(
            value = remoteUrl, onValueChange = { remoteUrl = it },
            label = { Text("remote engine url") },
            placeholder = { Text("http://192.168.1.50:8787") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = remoteKey, onValueChange = { remoteKey = it },
            label = { Text("engine key") },
            singleLine = true, modifier = Modifier.fillMaxWidth(),
        )
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
            if (onLog != null) {
                TextButton(onClick = onLog) { Text("VIEW LOG", color = Dim) }
            }
            TextButton(onClick = onClose) { Text("CANCEL", color = Dim) }
            Button(onClick = {
                onSave(initial.copy(url = url, key = apiKey, session = "", stack = stack, syncUrl = syncUrl, syncKey = syncKey, remoteUrl = remoteUrl, remoteKey = remoteKey))
            }) { Text("SAVE") }
        }
        if (onRescan != null) {
            Text(
                "full rescan — re-reads the whole camera index (use after " +
                    "deleting in-camera or swapping cards)",
                color = Dim, style = MaterialTheme.typography.bodySmall,
            )
            TextButton(onClick = onRescan) { Text("FULL RESCAN", color = Reject) }
        }
    }
}

@Composable
private fun CullScreen(
    api: Api, importDest: String, resumeTick: Int, settings: Settings,
    onSettings: () -> Unit, onAlbumUsed: (String) -> Unit, onLog: () -> Unit,
) {
    var shots by remember { mutableStateOf(listOf<Shot>()) }
    val decisions = remember { mutableStateOf(mutableMapOf<String, String>()) }
    var thumbStates by remember { mutableStateOf("") }
    var orient by remember { mutableStateOf("") }
    var immich by remember { mutableStateOf("") }
    var sick by remember { mutableStateOf(false) }
    var enginePosters by remember { mutableStateOf(true) } // assume until told otherwise
    var viewing by remember { mutableIntStateOf(-1) }
    var importing by remember { mutableStateOf("") }
    // The whole import status, so the dialog can draw stage lanes from it. The
    // header chip only ever had room for one number, and the one it showed was
    // the camera counter labelled as the upload.
    var impStatus by remember { mutableStateOf<JSONObject?>(null) }
    // what the next import would send, and what it holds back as already done
    var pendingShots by remember { mutableStateOf(0) }
    var alreadyImported by remember { mutableStateOf(0) }
    var showImport by remember { mutableStateOf(false) }
    // "clear all keeps": asked to confirm, then undoable until the import
    // dialog it lives in closes
    var confirmClear by remember { mutableStateOf(false) }
    var lastCleared by remember { mutableStateOf<List<String>>(emptyList()) }
    var clearNote by remember { mutableStateOf("") }
    val scope = rememberCoroutineScope()
    val poll = remember(api) { PollReporter(api, scope) }
    val lifecycle = LocalLifecycleOwner.current.lifecycle

    LaunchedEffect(Unit) {
        // The status poll carries the decisions map only when it changed since
        // the revision handed back. `adopted` is the map that revision
        // describes: every local edit installs a new map, so when the state no
        // longer holds that very instance something was edited here — and a
        // save that failed would leave it differing for good — so the poll
        // asks for the whole map again.
        var decisionsRev = ""
        var adopted: Map<String, String>? = null
        while (shots.isEmpty()) {
            try {
                val st = api.state()
                shots = st.shots
                decisions.value = st.decisions
                decisionsRev = st.decisionsRev
                adopted = decisions.value
                poll.ok()
            } catch (t: Throwable) {
                poll.failed("state", t)
            }
            if (shots.isEmpty()) delay(1000)
        }
        var lastHave = -1
        // Only while the activity is started. The engine service keeps the
        // process alive in the background, and this loop used to keep fetching
        // and parsing every state on the card with nothing on screen. Back in
        // front it polls at once.
        lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            while (true) {
                // one failed poll (process freeze while backgrounded, engine
                // restart) must not kill this loop — a dead loop is exactly
                // "thumbnails never load again until app restart"
                try {
                    val (t, o, im) = api.thumbStates()
                    thumbStates = t; orient = o; immich = im
                    val before = decisions.value
                    val st = api.status(if (before === adopted) decisionsRev else "")
                    sick = st.optBoolean("bulkSick") || st.optBoolean("partSick")
                    enginePosters = st.optBoolean("posters")
                    st.optJSONObject("pending")?.let { p ->
                        pendingShots = p.optInt("shots")
                        alreadyImported = p.optInt("imported")
                    }
                    // cross-device sync: adopt the engine's merged decision map so
                    // decisions made on other devices appear here (was loaded once).
                    // An edit made while this poll was out is newer than its
                    // answer; the next poll asks for the whole map and has it.
                    if (decisions.value === before) {
                        st.optJSONObject("decisions")?.let { d ->
                            val m = mutableMapOf<String, String>()
                            for (k in d.keys()) m[k] = d.getString(k)
                            decisions.value = m
                        }
                        decisionsRev = st.optString("decisionsRev")
                        adopted = decisions.value
                    }
                    val imp = st.getJSONObject("import")
                    impStatus = imp
                    if (imp.optBoolean("running")) {
                        // Camera and upload advance at the same time, so the chip
                        // names both rather than showing one and labelling it wrong.
                        val cam = imp.optJSONObject("camera")
                        val up = imp.optJSONObject("upload")
                        val parts = mutableListOf<String>()
                        if (cam != null) parts += "cam ${cam.optInt("files")}/${cam.optInt("filesTotal")}"
                        if (up != null && up.optString("state") != "n/a") {
                            parts += "immich ${up.optInt("files")}/${up.optInt("filesTotal")}"
                        }
                        importing = if (parts.isEmpty()) "importing…" else parts.joinToString(" · ")
                    } else if (importing.isNotEmpty() && importing != "import done") {
                        importing = imp.optString("error").ifEmpty { "import done" }
                    }
                    poll.ok()
                } catch (t: Throwable) {
                    poll.failed("status", t)
                }
                // poll fast while thumbnails are still landing (a scrub's new tiles
                // then show up promptly), and back off once the count stops moving
                val have = thumbStates.count { it == '1' }
                val populating = have != lastHave
                lastHave = have
                delay(if (populating) 600 else 2000)
            }
        }
    }

    if (shots.isEmpty()) {
        ConnectScreen("loading catalog…")
        return
    }

    // MMR fallback poster sweep — only when the engine can't make posters
    // itself (bundled ffmpeg missing). With ffmpeg, the engine's own idle
    // sweep produces video thumbnails exactly like desktop.
    val appCtx = LocalContext.current.applicationContext
    LaunchedEffect("posters") {
        delay(10_000) // let the first /api/status set enginePosters
        if (enginePosters) return@LaunchedEffect
        while (true) {
            var pending = 0
            for (shot in shots) {
                if (shot.kind != "video" || Posters.resolved(appCtx, shot)) continue
                pending++
                Posters.load(appCtx, api, shot)
                delay(400) // yield the link between videos
            }
            if (pending == 0) break
            delay(30_000)
        }
    }

    // hoisted above the viewer branch so grid scroll position survives
    // opening and closing the viewer
    val gridState = rememberLazyGridState()
    var returnTo by remember { mutableIntStateOf(-1) }

    // immich-style timeline rows: date headers between day groups. Shots
    // keep their original indices (thumbStates/orient/immich index by shot).
    val rows = remember(shots) {
        buildList {
            var curMonth = "\u0000"
            var curDay = "\u0000"
            shots.forEachIndexed { i, s ->
                val date = s.date
                val day = date.ifEmpty { s.folder }
                val month = if (date.length >= 7) date.substring(0, 7) else day
                if (month != curMonth) {
                    curMonth = month
                    curDay = "\u0000"
                    add(TimelineRow.MonthHeader(month, prettyMonth(month)))
                }
                if (day != curDay) {
                    curDay = day
                    add(TimelineRow.DayHeader(prettyDay(day)))
                }
                add(TimelineRow.Cell(s, i))
            }
        }
    }
    val rowOfShot = remember(rows) {
        IntArray(shots.size).also { arr ->
            rows.forEachIndexed { r, row -> if (row is TimelineRow.Cell) arr[row.index] = r }
        }
    }
    val shotAtRow = remember(rows) {
        IntArray(rows.size).also { arr ->
            var last = 0
            rows.forEachIndexed { r, row ->
                if (row is TimelineRow.Cell) last = row.index
                arr[r] = last
            }
        }
    }

    if (viewing >= 0) {
        Viewer(
            api, shots, thumbStates, orient, resumeTick, decisions,
            start = viewing,
            onClose = { page ->
                viewing = -1
                returnTo = page
            },
        )
        return
    }

    Column(Modifier.fillMaxSize().background(Color(0xFF0B0C0B)).safeDrawingPadding()) {
        Row(
            Modifier.fillMaxWidth().background(Panel).padding(10.dp),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            val decMap = decisions.value
            val kept = remember(decMap) { decMap.count { it.value == "keep" } }
            val rejected = remember(decMap) { decMap.count { it.value == "reject" } }
            Column(Modifier.clickable(onClick = onLog)) {
                Text("K $kept  X $rejected  · ${shots.size - kept - rejected}", color = Color.White)
                val have = remember(thumbStates) { thumbStates.count { it == '1' } }
                val exKnown = remember(orient) { orient.count { it in '1'..'8' } }
                val exTotal = remember(orient) { orient.count { it != '-' } }
                Text(
                    "th $have/${shots.size} · ex $exKnown/$exTotal" + if (sick) " · CAMERA SICK" else "",
                    color = if (sick) Reject else Dim,
                    style = MaterialTheme.typography.bodySmall,
                )
            }
            if (importing.isNotEmpty()) Text(importing, color = Amber)
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(
                    "⚙",
                    color = Dim, fontSize = 22.sp,
                    modifier = Modifier.clickable(onClick = onSettings).padding(horizontal = 10.dp),
                )
                Button(onClick = { showImport = true }) { Text("IMPORT") }
            }
        }

        LaunchedEffect(returnTo) {
            // land the grid where the viewer left off
            if (returnTo >= 0) {
                gridState.scrollToItem((rowOfShot.getOrElse(returnTo) { 0 } - 4).coerceAtLeast(0))
                returnTo = -1
            }
        }
        LaunchedEffect(shots.isEmpty()) {
            // steer the thumbnail sweep at whatever the user is looking at
            snapshotFlow {
                gridState.firstVisibleItemIndex + gridState.layoutInfo.visibleItemsInfo.size / 2
            }
                .distinctUntilChanged()
                .collectLatest { row ->
                    delay(400) // settle after flings
                    api.thumbHint(shotAtRow.getOrElse(row.coerceIn(0, rows.lastIndex)) { 0 })
                }
        }
        // scroll-ahead preloading: warm Coil with the tiles about to enter
        // the viewport (byte-identical requests share cache keys with the
        // cells), so flings land on ready bitmaps instead of blanks
        val preloadCtx = LocalContext.current
        LaunchedEffect(shots.isEmpty()) {
            if (shots.isEmpty()) return@LaunchedEffect
            val loader = coil.Coil.imageLoader(preloadCtx)
            val inflight = ArrayList<coil.request.Disposable>()
            snapshotFlow {
                val first = gridState.firstVisibleItemIndex
                val last = gridState.layoutInfo.visibleItemsInfo.lastOrNull()?.index ?: first
                first to last
            }
                .distinctUntilChanged()
                .collectLatest { (firstRow, lastRow) ->
                    if (gridState.isScrollInProgress) delay(180) // let a fling/scrub settle
                    // cancel the previous window's warmers before enqueuing the
                    // new one. isScrollInProgress flickers between the
                    // scrubber's scrollToItem calls, so the delay above does NOT
                    // reliably suppress intermediate windows — without this, a
                    // long scrub leaves thousands of fire-and-forget requests
                    // hogging Coil ahead of the tiles you actually land on
                    // (that was the "takes a while to populate, worse the
                    // further you scrub" lag; the engine serves a screenful in
                    // well under a second on its own).
                    inflight.forEach { it.dispose() }
                    inflight.clear()
                    val first = shotAtRow.getOrElse(firstRow.coerceIn(0, rows.lastIndex)) { 0 }
                    val last = shotAtRow.getOrElse(lastRow.coerceIn(0, rows.lastIndex)) { 0 }
                    // visible span first (they are on screen NOW), then ahead,
                    // then behind — Coil serves them roughly in enqueue order
                    val visible = first..last
                    val ahead = (last + 1)..minOf(last + 60, shots.lastIndex)
                    val behind = maxOf(first - 30, 0) until first
                    for (i in visible + ahead + behind) {
                        if (thumbStates.getOrNull(i) != '1') continue
                        val shot = shots[i]
                        inflight.add(
                            loader.enqueue(
                                thumbRequest(preloadCtx, api, shot.id, orient.getOrNull(i) ?: '0'),
                            ),
                        )
                    }
                }
        }
        // pinch to change images-per-row (persisted); Immich-style
        val ctxCols = LocalContext.current
        var cols by remember {
            mutableIntStateOf(
                ctxCols.getSharedPreferences("ui", android.content.Context.MODE_PRIVATE)
                    .getInt("gridCols", 3).coerceIn(2, 7),
            )
        }
        var pinchAccum by remember { mutableFloatStateOf(1f) }
        Box(
            Modifier.fillMaxSize().pointerInput(Unit) {
                // Initial pass: the parent sees pointer events BEFORE the
                // LazyGrid's scroll consumes them. We only consume (and act)
                // on 2+ finger pinches; single-finger drags pass through so
                // scrolling still works.
                awaitEachGesture {
                    awaitFirstDown(requireUnconsumed = false, pass = PointerEventPass.Initial)
                    do {
                        val event = awaitPointerEvent(PointerEventPass.Initial)
                        if (event.changes.count { it.pressed } >= 2) {
                            val zoom = event.calculateZoom()
                            if (zoom != 1f) {
                                pinchAccum *= zoom
                                val next = when {
                                    pinchAccum > 1.18f && cols > 2 -> cols - 1
                                    pinchAccum < 0.85f && cols < 7 -> cols + 1
                                    else -> cols
                                }
                                if (next != cols) {
                                    cols = next
                                    pinchAccum = 1f
                                    ctxCols.getSharedPreferences("ui", android.content.Context.MODE_PRIVATE)
                                        .edit().putInt("gridCols", next).apply()
                                }
                                event.changes.forEach { it.consume() }
                            }
                        }
                    } while (event.changes.any { it.pressed })
                }
            },
        ) {
            LazyVerticalGrid(columns = GridCells.Fixed(cols), Modifier.fillMaxSize(), state = gridState) {
                items(
                    count = rows.size,
                    key = { r ->
                        // Headers follow catalog order, so a month or day
                        // that comes round again (a camera clock reset, a
                        // second body's files) gets a second header. The row
                        // number keeps its key unique: a repeated key throws.
                        when (val row = rows[r]) {
                            is TimelineRow.MonthHeader -> "m:$r:" + row.month
                            is TimelineRow.DayHeader -> "d:$r:" + row.label
                            is TimelineRow.Cell -> row.shot.id
                        }
                    },
                    contentType = { r ->
                        when (rows[r]) {
                            is TimelineRow.MonthHeader -> "month"
                            is TimelineRow.DayHeader -> "day"
                            is TimelineRow.Cell -> (rows[r] as TimelineRow.Cell).shot.kind
                        }
                    },
                    span = { r ->
                        if (rows[r] is TimelineRow.Cell) GridItemSpan(1) else GridItemSpan(maxLineSpan)
                    },
                ) { r ->
                    when (val row = rows[r]) {
                        is TimelineRow.MonthHeader -> MonthHeaderView(row.label)
                        is TimelineRow.DayHeader -> DayHeaderView(row.label)
                        is TimelineRow.Cell -> {
                            val i = row.index
                            val shot = row.shot
                            GridCell(
                                api, shot,
                                hasThumb = thumbStates.getOrNull(i) == '1',
                                orientC = orient.getOrNull(i) ?: '0',
                                uploaded = immich.getOrNull(i) == '1',
                                decision = decisions.value[shot.id] ?: "",
                                tick = resumeTick,
                                onClick = { viewing = i },
                            )
                        }
                    }
                }
            }
            TimelineScrubber(
                gridState = gridState,
                rows = rows,
                modifier = Modifier.align(Alignment.CenterEnd),
            )
        }
    }

    if (showImport) {
        ImportDialog(
            initialAlbum = settings.album,
            immichConfigured = settings.url.isNotEmpty() && settings.key.isNotEmpty(),
            pendingShots = pendingShots,
            alreadyImported = alreadyImported,
            status = impStatus,
            onStart = { album, reimport ->
                importing = "importing…"
                onAlbumUsed(album)
                scope.launch { runCatching { api.startImport(importDest, album, reimport) } }
                // Stays open: this is the only place the progress lanes are
                // drawn, and closing on start hid the whole import.
            },
            onCancel = {
                showImport = false
                lastCleared = emptyList() // undo is offered for this dialog only
                clearNote = ""
            },
            keeps = decisions.value.count { it.value == "keep" },
            canUndoClear = lastCleared.isNotEmpty(),
            clearNote = clearNote,
            onClearKeeps = { confirmClear = true },
            onUndoClear = {
                val ids = lastCleared
                scope.launch {
                    runCatching { api.setDecisions(ids, "keep") }
                        .onSuccess {
                            decisions.value = decisions.value.toMutableMap().apply { ids.forEach { put(it, "keep") } }
                            lastCleared = emptyList()
                            clearNote = "restored ${ids.size} keeps"
                        }
                        .onFailure { clearNote = "undo failed: ${it.message}" }
                }
            },
        )
    }

    if (confirmClear) {
        val keeps = decisions.value.count { it.value == "keep" }
        AlertDialog(
            onDismissRequest = { confirmClear = false },
            containerColor = Panel,
            title = { Text("Clear all $keeps keeps?") },
            text = {
                Text(
                    (if (pendingShots > 0) "$pendingShots of them are not imported yet. "
                    else "All of them are already imported. ") +
                        "You can undo this until you close the import dialog.",
                    color = Dim,
                )
            },
            confirmButton = {
                TextButton(onClick = {
                    confirmClear = false
                    scope.launch {
                        runCatching { api.clearKeeps() }
                            .onSuccess { ids ->
                                decisions.value = decisions.value.toMutableMap().apply { ids.forEach { remove(it) } }
                                lastCleared = ids
                                clearNote = "cleared ${ids.size} keeps"
                            }
                            .onFailure { clearNote = "clearing keeps failed: ${it.message}" }
                    }
                }) { Text("CLEAR", color = Reject) }
            },
            dismissButton = {
                TextButton(onClick = { confirmClear = false }) { Text("CANCEL", color = Dim) }
            },
        )
    }
}

/** Binary units labelled GB/MB, matching humanBytes on the other clients. */
private fun humanBytes(n: Long): String = when {
    n >= 1L shl 30 -> String.format("%.2f GB", n.toDouble() / (1L shl 30))
    n >= 1L shl 20 -> String.format("%.1f MB", n.toDouble() / (1L shl 20))
    else -> "${n / 1024} KB"
}

private fun humanRate(bps: Double): String = when {
    bps >= 1L shl 20 -> String.format("%.1f MB/s", bps / (1L shl 20))
    bps >= 1L shl 10 -> String.format("%.0f KB/s", bps / (1L shl 10))
    else -> String.format("%.0f B/s", bps)
}

/**
 * One stage of an import. Copy, hash and upload overlap by design, so every
 * lane is drawn on every tick and any number of them may be moving — there is
 * no "current step" to highlight.
 *
 * Bars are byte-denominated wherever bytes are known: a file count cannot tell
 * a 25 MB JPEG from a 62 MB RAF, and that gap is most of a JPG+RAF import.
 */
@Composable
private fun StageLane(name: String, color: Color, stage: JSONObject?, counter: String) {
    val state = stage?.optString("state") ?: "pending"
    if (state == "n/a") return
    val pending = state == "pending"
    val num = stage?.optLong("bytes")?.takeIf { stage.optLong("bytesTotal") > 0 }
        ?: stage?.optLong("files") ?: 0L
    val den = stage?.optLong("bytesTotal")?.takeIf { it > 0 }
        ?: stage?.optLong("filesTotal") ?: 0L
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            Text(name, color = if (pending) Muted else color,
                style = MaterialTheme.typography.labelSmall)
            Spacer(Modifier.weight(1f))
            Text(counter, color = if (pending) Muted else Dim,
                style = MaterialTheme.typography.labelSmall)
        }
        // Plain track + fill rather than LinearProgressIndicator: Material's
        // indicator draws rounded caps, a track gap and a stop dot, none of
        // which the other clients have.
        Box(Modifier.fillMaxWidth().height(4.dp).background(Line)) {
            val frac = if (den > 0L) (num.toFloat() / den.toFloat()).coerceIn(0f, 1f) else 0f
            Box(Modifier.fillMaxWidth(frac).height(4.dp).background(color))
        }
    }
}

@Composable
private fun ImportDialog(
    initialAlbum: String, immichConfigured: Boolean,
    pendingShots: Int, alreadyImported: Int, status: JSONObject?,
    onStart: (String, Boolean) -> Unit, onCancel: () -> Unit,
    keeps: Int, canUndoClear: Boolean, clearNote: String,
    onClearKeeps: () -> Unit, onUndoClear: () -> Unit,
) {
    var album by remember { mutableStateOf(initialAlbum) }
    var reimport by remember { mutableStateOf(false) }
    Dialog(onDismissRequest = onCancel) {
        Column(
            Modifier.background(Panel).padding(20.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Text("import keepers", color = Amber, style = MaterialTheme.typography.titleMedium)
            Text(
                if (immichConfigured) {
                    "copies keepers to phone storage, then uploads to Immich"
                } else {
                    "copies keepers to phone storage\n(configure Immich in settings to upload)"
                },
                color = Dim, style = MaterialTheme.typography.bodySmall,
            )
            if (immichConfigured) {
                OutlinedTextField(
                    value = album, onValueChange = { album = it },
                    label = { Text("immich album (optional)") },
                    singleLine = true, modifier = Modifier.fillMaxWidth(),
                )
            }
            // "keep" is a queue: shots already imported drop out, so finishing
            // one event does not re-send it into the next event's album.
            if (alreadyImported > 0) {
                Text(
                    "$pendingShots shots this run  ($alreadyImported already imported — skipped)",
                    color = Dim, style = MaterialTheme.typography.bodySmall,
                )
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Checkbox(checked = reimport, onCheckedChange = { reimport = it })
                    Text("re-import already imported", color = Dim,
                        style = MaterialTheme.typography.bodySmall)
                }
            }
            val running = status?.optBoolean("running") == true
            val phase = status?.optString("phase") ?: ""
            if (running || phase == "done" || phase == "error") {
                val elapsed = status?.optInt("elapsedSec") ?: 0
                Text(
                    "IMPORT" + (if (elapsed > 0) "  ${elapsed / 60}:%02d".format(elapsed % 60) else "")
                        + (if (running) "" else " — finished"),
                    color = Amber, style = MaterialTheme.typography.labelSmall,
                )
                val cam = status?.optJSONObject("camera")
                val up = status?.optJSONObject("upload")
                val stk = status?.optJSONObject("stack")
                val ver = status?.optJSONObject("verify")

                val camBits = buildList {
                    add("${cam?.optInt("files") ?: 0} / ${cam?.optInt("filesTotal") ?: 0}")
                    add(humanBytes(cam?.optLong("bytes") ?: 0L))
                    (cam?.optInt("cached") ?: 0).takeIf { it > 0 }?.let { add("$it cached") }
                    (cam?.optDouble("rate") ?: 0.0).takeIf { it > 0 }?.let { add(humanRate(it)) }
                }
                StageLane("CAMERA", Keep, cam, camBits.joinToString(" · "))

                val upBits = buildList {
                    add("${up?.optInt("files") ?: 0} / ${up?.optInt("filesTotal") ?: 0}")
                    add(humanBytes(up?.optLong("bytes") ?: 0L))
                    (up?.optDouble("rate") ?: 0.0).takeIf { it > 0 }?.let { add(humanRate(it)) }
                    (up?.optInt("failed") ?: 0).takeIf { it > 0 }?.let { add("$it failed") }
                }
                StageLane("UPLOAD", Immich, up, upBits.joinToString(" · "))

                val stkBits = buildList {
                    add("${stk?.optInt("files") ?: 0} / ${stk?.optInt("filesTotal") ?: 0} pairs")
                    (stk?.optDouble("rate") ?: 0.0).takeIf { it > 0 }
                        ?.let { add(String.format("%.1f pairs/s", it)) }
                    (stk?.optInt("failed") ?: 0).takeIf { it > 0 }?.let { add("$it failed") }
                }
                StageLane("STACK", Buffered, stk, stkBits.joinToString(" · "))

                // Verify is one bulk checksum query lasting a second or two, so
                // it is a status line rather than a bar nobody can watch.
                if ((ver?.optString("state") ?: "n/a") != "n/a") {
                    val verPending = ver?.optString("state") == "pending"
                    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                        Text("VERIFY", color = if (verPending) Muted else Dim,
                            style = MaterialTheme.typography.labelSmall)
                        Spacer(Modifier.weight(1f))
                        Text(
                            if (verPending) "after the last upload"
                            else "${ver?.optInt("files") ?: 0} / ${ver?.optInt("filesTotal") ?: 0} on server",
                            color = if (verPending) Muted else Dim,
                            style = MaterialTheme.typography.labelSmall,
                        )
                    }
                }

                // Per-file bytes: a multi-GB video holds every lane counter
                // still for minutes at a time.
                val fileTotal = status?.optLong("fileTotal") ?: 0L
                if (fileTotal > 0L) {
                    val sent = status?.optLong("fileSent") ?: 0L
                    val rate = status?.optDouble("rateBps") ?: 0.0
                    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                            Text(status?.optString("file") ?: "", color = Color(0xFFECE9E0),
                                style = MaterialTheme.typography.labelSmall)
                            Spacer(Modifier.weight(1f))
                            Text(
                                humanBytes(sent) + " / " + humanBytes(fileTotal)
                                    + (if (rate > 0) " · " + humanRate(rate) else ""),
                                color = Dim, style = MaterialTheme.typography.labelSmall,
                            )
                        }
                        Box(Modifier.fillMaxWidth().height(3.dp).background(Line)) {
                            val frac = (sent.toFloat() / fileTotal.toFloat()).coerceIn(0f, 1f)
                            Box(Modifier.fillMaxWidth(frac).height(3.dp).background(Amber))
                        }
                    }
                }
                status?.optString("error")?.takeIf { it.isNotEmpty() }?.let {
                    Text(it, color = Reject, style = MaterialTheme.typography.bodySmall)
                }
            }
            if (clearNote.isNotEmpty()) {
                Text(clearNote, color = Dim, style = MaterialTheme.typography.bodySmall)
            }
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                // Clearing every keep sits beside the import it usually follows;
                // its undo replaces it for as long as this dialog stays open.
                if (canUndoClear) {
                    TextButton(onClick = onUndoClear) { Text("UNDO CLEAR", color = Amber) }
                } else {
                    TextButton(onClick = onClearKeeps, enabled = keeps > 0) {
                        Text("CLEAR KEEPS", color = if (keeps > 0) Reject else Muted)
                    }
                }
                Spacer(Modifier.weight(1f))
                TextButton(onClick = onCancel) { Text(if (running) "HIDE" else "CLOSE", color = Dim) }
                Button(onClick = { onStart(album, reimport) }, enabled = !running) { Text("START") }
            }
        }
    }
}

@Composable
private fun GridCell(
    api: Api, shot: Shot, hasThumb: Boolean, orientC: Char,
    uploaded: Boolean, decision: String, tick: Int, onClick: () -> Unit,
) {
    Box(
        Modifier.padding(1.dp).aspectRatio(1.48f).background(Tile).clickable(onClick = onClick),
    ) {
        val ctx = LocalContext.current
        // build the Coil request once per cell and keep it stable while thumb
        // state / orient stream in. a fresh ImageRequest each recomposition
        // makes AsyncImage restart the load and churns allocations — that was
        // the tail of slow frames during a fling.
        val thumbReq = remember(shot.id, orientC) { thumbRequest(ctx, api, shot.id, orientC) }
        if (shot.kind == "video") {
            if (hasThumb) {
                // engine-made poster (bundled ffmpeg) served like any thumb
                AsyncImage(
                    model = thumbReq,
                    contentDescription = shot.base,
                    modifier = Modifier.fillMaxSize(),
                    contentScale = ContentScale.Crop,
                )
            } else {
                // memory first (composition-safe); disk stats on IO only
                val poster by produceState(initialValue = Posters.fromMemory(shot), shot.id) {
                    while (value == null) {
                        val (p, dead) = withContext(Dispatchers.IO) {
                            Posters.cached(ctx, shot) to Posters.failed(ctx, shot)
                        }
                        value = p
                        if (p != null || dead) break
                        delay(4000) // the poster sweep may fill it in
                    }
                }
                poster?.let {
                    AsyncImage(
                        model = it,
                        contentDescription = shot.base,
                        modifier = Modifier.fillMaxSize(),
                        contentScale = ContentScale.Crop,
                    )
                }
            }
            Box(
                Modifier.size(26.dp).align(Alignment.Center)
                    .background(Color(0x800B0C0B), androidx.compose.foundation.shape.CircleShape),
                contentAlignment = Alignment.Center,
            ) { Text("\u25B6", color = Color(0xFFECE9E0), fontSize = 10.sp) }
        } else if (hasThumb) {
            AsyncImage(
                model = thumbReq,
                contentDescription = shot.base,
                modifier = Modifier.fillMaxSize(),
                contentScale = ContentScale.Crop,
            )
        }
        if (uploaded) {
            Box(
                Modifier.padding(4.dp).size(9.dp)
                    .border(2.dp, Immich, androidx.compose.foundation.shape.CircleShape)
                    .align(Alignment.TopEnd),
            )
        }
        if (decision.isNotEmpty()) {
            Box(
                Modifier.fillMaxWidth().height(6.dp)
                    .background(if (decision == "keep") Keep else Reject)
                    .align(Alignment.BottomStart),
            )
        } else {
            // undecided hairline: the slot reads "not yet", not empty
            Box(
                Modifier.fillMaxWidth().height(3.dp)
                    .background(Color(0x14FFFFFF))
                    .align(Alignment.BottomStart),
            )
        }
    }
}

@Composable
private fun Viewer(
    api: Api, shots: List<Shot>, thumbStates: String, orient: String, tick: Int,
    decisions: androidx.compose.runtime.MutableState<MutableMap<String, String>>,
    start: Int, onClose: (Int) -> Unit,
) {
    val pager = rememberPagerState(initialPage = start) { shots.size }
    val scope = rememberCoroutineScope()
    val film = rememberLazyListState()
    // shared viewer zoom/pan: pages inherit it, so tapping through the
    // timeline compares the same crop across shots
    val viewerZoom = remember { mutableFloatStateOf(1f) }
    val viewerPan = remember { mutableStateOf(Offset.Zero) }

    BackHandler { onClose(pager.currentPage) }

    LaunchedEffect(pager.currentPage) {
        // the buffer window and the timeline both follow the swipe
        api.cursor(pager.currentPage)
        film.animateScrollToItem((pager.currentPage - 2).coerceAtLeast(0))
    }
    val filmCtx = LocalContext.current
    LaunchedEffect(pager.currentPage) {
        // warm the filmstrip around the current page
        val loader = coil.Coil.imageLoader(filmCtx)
        val page = pager.currentPage
        for (i in maxOf(0, page - 30)..minOf(shots.lastIndex, page + 30)) {
            if (thumbStates.getOrNull(i) != '1') continue
            loader.enqueue(
                thumbRequest(filmCtx, api, shots[i].id, orient.getOrNull(i) ?: '0'),
            )
        }
    }
    val decodeCtx = LocalContext.current
    // decode-ahead requests by shot id. A frame that leaves the window is
    // cancelled; one still in it keeps its request. Each page change used to
    // enqueue the whole window afresh and drop the handles, so a fast swipe
    // stacked duplicate fetches and 26 MP decodes of the same frames — each
    // also holding one of the engine's per-host connections while it waited.
    val decodeAhead = remember { HashMap<String, coil.request.Disposable>() }
    DisposableEffect(Unit) {
        onDispose { decodeAhead.values.forEach { it.dispose() }; decodeAhead.clear() }
    }
    LaunchedEffect(pager.currentPage) {
        // decode-ahead: the frames are already downloaded, so keep a
        // forward-biased window DECODED in the memory cache — a fast swipe then
        // lands on a ready bitmap instead of a 26MP decode.
        val loader = coil.Coil.imageLoader(decodeCtx)
        val page = pager.currentPage
        val window = (((page + 1)..(page + 8)) + ((page - 2) until page))
            .filter { it in shots.indices && shots[it].kind != "video" }
            .map { shots[it].id }
        val keep = window.toSet()
        decodeAhead.keys.retainAll { id ->
            (id in keep).also { if (!it) decodeAhead[id]?.dispose() }
        }
        for (id in window) {
            // finished (or failed) requests count as disposed: enqueueing a
            // finished one again is a memory-cache hit
            if (decodeAhead[id]?.isDisposed == false) continue
            decodeAhead[id] = loader.enqueue(displayRequest(decodeCtx, api, id))
        }
    }

    Column(Modifier.fillMaxSize().background(Color.Black).safeDrawingPadding()) {
        Row(
            Modifier.fillMaxWidth().background(Panel).padding(8.dp),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                "‹ grid", color = Amber,
                modifier = Modifier.clickable { onClose(pager.currentPage) }.padding(8.dp),
            )
            val shot = shots[pager.currentPage]
            Text("${shot.folder}/${shot.base}", color = Color.White)
            Text("${pager.currentPage + 1}/${shots.size}", color = Dim)
        }

        HorizontalPager(state = pager, modifier = Modifier.weight(1f), beyondViewportPageCount = 2) { page ->
            val shot = shots[page]
            if (shot.kind == "video") {
                VideoPlayer(api, shot, active = page == pager.currentPage)
            } else {
                ZoomableImage(api, shot, viewerZoom, viewerPan, active = page == pager.settledPage)
            }
        }

        // timeline: tap to jump, amber outline marks the current shot
        LazyRow(state = film, modifier = Modifier.fillMaxWidth().background(Panel)) {
            listItemsIndexed(shots, key = { _, s -> s.id }, contentType = { _, s -> s.kind }) { i, shot ->
                val current = i == pager.currentPage
                Box(
                    Modifier.padding(2.dp).width(64.dp).height(44.dp)
                        .background(Color(0xFF1D201D))
                        .then(if (current) Modifier.border(2.dp, Amber) else Modifier)
                        .clickable { scope.launch { pager.scrollToPage(i) } },
                ) {
                    val ctx = LocalContext.current
                    val posterFile by produceState(initialValue = Posters.fromMemory(shot), shot.id) {
                        if (value == null) {
                            value = withContext(Dispatchers.IO) { Posters.cached(ctx, shot) }
                        }
                    }
                    val model: Any? = if (thumbStates.getOrNull(i) == '1') {
                        thumbRequest(ctx, api, shot.id, orient.getOrNull(i) ?: '0')
                    } else if (shot.kind == "video") {
                        posterFile
                    } else null
                    model?.let {
                        AsyncImage(
                            model = it,
                            contentDescription = shot.base,
                            modifier = Modifier.fillMaxSize(),
                            contentScale = ContentScale.Crop,
                        )
                    }
                    decisions.value[shot.id]?.let { d ->
                        Box(
                            Modifier.fillMaxWidth().height(3.dp)
                                .background(if (d == "keep") Keep else Reject)
                                .align(Alignment.BottomStart),
                        )
                    }
                }
            }
        }

        val shot = shots[pager.currentPage]
        val decision = decisions.value[shot.id] ?: ""
        Row(
            Modifier.fillMaxWidth().background(Panel).padding(10.dp),
            horizontalArrangement = Arrangement.SpaceEvenly,
        ) {
            CullButton("REJECT", Reject, decision == "reject") {
                scope.launch {
                    setDecision(api, decisions, shot.id, if (decision == "reject") "" else "reject")
                    if (decision != "reject" && pager.currentPage < shots.size - 1) {
                        pager.animateScrollToPage(pager.currentPage + 1)
                    }
                }
            }
            CullButton("KEEP", Keep, decision == "keep") {
                scope.launch {
                    setDecision(api, decisions, shot.id, if (decision == "keep") "" else "keep")
                    if (decision != "keep" && pager.currentPage < shots.size - 1) {
                        pager.animateScrollToPage(pager.currentPage + 1)
                    }
                }
            }
        }
    }
}

/**
 * Full-screen photo with pinch-zoom, pan and double-tap. At 1x, touches
 * pass through to the pager (swipe navigation); once pinching starts or the
 * image is zoomed, gestures are consumed here. Browsing loads a 4096px
 * decode; zooming in overlays the full-resolution image for 100% sharpness
 * checks (only for the page being zoomed — 26 MP bitmaps are ~100 MB each).
 */
@Composable
private fun ZoomableImage(
    api: Api, shot: Shot,
    zoomState: androidx.compose.runtime.MutableFloatState,
    panState: androidx.compose.runtime.MutableState<Offset>,
    // the page the pager has settled on. Zoom is shared by every composed
    // page (up to five), and each used to load its own full-resolution
    // overlay once zoomed — ~100 MB a frame — where only this one is seen.
    active: Boolean,
) {
    var retry by remember(shot.id) { mutableIntStateOf(0) }
    // shared across pages: advancing keeps the zoom + crop ("same detail,
    // next frame"); resets when the viewer opens
    var scale by zoomState
    var offset by panState
    var box by remember { mutableStateOf(IntSize.Zero) }
    val scope = rememberCoroutineScope()
    // read through derivedStateOf: the page then recomposes when zoom crosses
    // the threshold, not on every touch event of a pinch
    val zoomedIn by remember { derivedStateOf { zoomState.floatValue > 1.3f } }

    fun clamp() {
        val maxX = box.width * (scale - 1f) / 2f
        val maxY = box.height * (scale - 1f) / 2f
        offset = Offset(offset.x.coerceIn(-maxX, maxX), offset.y.coerceIn(-maxY, maxY))
    }

    Box(
        // Clipped to the page: zoom is shared by every composed page, and an
        // unclipped neighbour scaled 3x drew over the page being looked at
        // (and over the top bar), so zooming showed the wrong photo.
        Modifier.fillMaxSize()
            .clipToBounds()
            .onSizeChanged { box = it }
            .pointerInput(shot.id) {
                awaitEachGesture {
                    var pinching = false
                    awaitFirstDown(requireUnconsumed = false)
                    while (true) {
                        val event = awaitPointerEvent()
                        if (event.changes.none { it.pressed }) break
                        if (event.changes.size > 1) pinching = true
                        if (!pinching && scale <= 1.01f) continue // pager owns 1x swipes
                        val zoom = event.calculateZoom()
                        val pan = event.calculatePan()
                        val centroid = event.calculateCentroid()
                        val newScale = (scale * zoom).coerceIn(1f, 8f)
                        if (centroid.isSpecified && box != IntSize.Zero) {
                            val center = Offset(box.width / 2f, box.height / 2f)
                            val rel = centroid - center
                            offset = (offset + pan - rel) * (newScale / scale) + rel
                        } else {
                            offset += pan
                        }
                        scale = newScale
                        clamp()
                        event.changes.forEach { it.consume() }
                    }
                    if (scale <= 1.01f) {
                        scale = 1f
                        offset = Offset.Zero
                    }
                }
            }
            .pointerInput("tap-" + shot.id) {
                detectTapGestures(onDoubleTap = { tap ->
                    if (scale > 1.01f) {
                        scale = 1f
                        offset = Offset.Zero
                    } else if (box != IntSize.Zero) {
                        scale = 3f
                        val center = Offset(box.width / 2f, box.height / 2f)
                        offset = (center - tap) * scale
                        clamp()
                    }
                })
            },
    ) {
        Box(
            Modifier.fillMaxSize().graphicsLayer {
                scaleX = scale
                scaleY = scale
                translationX = offset.x
                translationY = offset.y
            },
        ) {
            SubcomposeAsyncImage(
                model = displayRequest(LocalContext.current, api, shot.id, retry),
                loading = {
                    // only on the page being looked at: an indeterminate
                    // spinner draws every frame, and neighbours loading
                    // off screen kept the display busy for nothing
                    if (active) {
                        Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                            CircularProgressIndicator(color = Amber)
                        }
                    }
                },
                error = {
                    Box(
                        Modifier.fillMaxSize().clickable {
                            retry++
                            scope.launch { api.retryShot(shot.id) }
                        },
                        contentAlignment = Alignment.Center,
                    ) {
                        Text("load failed — tap to retry", color = Reject)
                    }
                },
                contentDescription = shot.base,
                modifier = Modifier.fillMaxSize(),
                contentScale = ContentScale.Fit,
            )
            if (active && zoomedIn) {
                // full-res overlay: invisible until decoded, then pixel-sharp.
                // Its own memory-cache key: under the shared URL key the
                // oversized bitmap displaced the 1536 px one, which then had
                // to be decoded again.
                AsyncImage(
                    model = ImageRequest.Builder(LocalContext.current)
                        .data(api.imageUrl(shot.id))
                        .memoryCacheKey(api.imageUrl(shot.id) + "#full")
                        .size(coil.size.Size.ORIGINAL)
                        .diskCachePolicy(frameDiskCache(api))
                        .build(),
                    contentDescription = null,
                    modifier = Modifier.fillMaxSize(),
                    contentScale = ContentScale.Fit,
                )
            }
        }
    }
}

// hand the camera back NOW: the engine-side stream otherwise idles 20s
// holding the claim, blocking sweeps and poster fetches after every video
// peek. Fire-and-forget from a dispose callback, so no composable scope.
@OptIn(kotlinx.coroutines.DelicateCoroutinesApi::class)
internal fun releaseCameraStream(api: Api) {
    kotlinx.coroutines.GlobalScope.launch { api.releaseStream() }
}

/** Timeline rows: a month band, a day header, or a shot cell. */
internal sealed class TimelineRow {
    data class MonthHeader(val month: String, val label: String) : TimelineRow()
    data class DayHeader(val label: String) : TimelineRow()
    data class Cell(val shot: Shot, val index: Int) : TimelineRow()
}

private val monthFmt = java.time.format.DateTimeFormatter.ofPattern("MMMM yyyy")
private val monthShortFmt = java.time.format.DateTimeFormatter.ofPattern("MMM yyyy")
private val dayFmt = java.time.format.DateTimeFormatter.ofPattern("EEE, MMM d, yyyy")

private fun monthDate(key: String) = runCatching {
    java.time.YearMonth.parse(key).atDay(1)
}.getOrNull()

private fun prettyMonth(key: String): String =
    monthDate(key)?.format(monthFmt) ?: key

private fun prettyMonthShort(key: String): String =
    monthDate(key)?.format(monthShortFmt) ?: key

private fun prettyDay(day: String): String = runCatching {
    java.time.LocalDate.parse(day).format(dayFmt)
}.getOrDefault(day)

@Composable
private fun MonthHeaderView(label: String) {
    Text(
        label,
        color = Color.White,
        style = MaterialTheme.typography.headlineSmall,
        modifier = Modifier.fillMaxWidth().padding(start = 12.dp, top = 20.dp, bottom = 4.dp),
    )
}

@Composable
private fun DayHeaderView(label: String) {
    Text(
        label,
        color = Color(0xFFCED2C9),
        style = MaterialTheme.typography.bodyMedium,
        modifier = Modifier.fillMaxWidth().padding(start = 12.dp, top = 10.dp, bottom = 6.dp),
    )
}

private data class ScrubMark(val row: Int, val frac: Float, val short: String)

/**
 * Immich-style scrubber: a right-edge rail of month labels positioned by
 * their place in the timeline, with a draggable handle that shows a month
 * bubble and jumps the grid. Fades in while scrolling or dragging.
 */
@Composable
private fun TimelineScrubber(
    gridState: androidx.compose.foundation.lazy.grid.LazyGridState,
    rows: List<TimelineRow>,
    modifier: Modifier = Modifier,
) {
    if (rows.size < 2) return
    val scope = rememberCoroutineScope()
    var dragging by remember { mutableStateOf(false) }
    var frac by remember { mutableFloatStateOf(0f) }
    var trackH by remember { mutableIntStateOf(0) }

    // one mark per month band, positioned at its fraction down the list
    val marks = remember(rows) {
        rows.mapIndexedNotNull { r, row ->
            (row as? TimelineRow.MonthHeader)?.let {
                ScrubMark(r, r.toFloat() / rows.lastIndex, prettyMonthShort(it.month))
            }
        }
    }
    fun monthAtFrac(f: Float): String {
        val target = (f * rows.lastIndex).toInt()
        return marks.lastOrNull { it.row <= target }?.short ?: marks.firstOrNull()?.short ?: ""
    }

    // isScrollInProgress flips only at scroll START/STOP, so this
    // recomposes rarely; the handle POSITION is read in a layout lambda
    // below, so scrolling never recomposes this whole subtree (that
    // per-frame recomposition was the timeline lag)
    val alpha by animateFloatAsState(
        if (dragging || gridState.isScrollInProgress) 1f else 0f, label = "scrubAlpha",
    )

    val density = LocalDensity.current
    val handlePx = with(density) { 44.dp.toPx() }
    val labelStepPx = with(density) { 22.dp.toPx() }

    Box(
        modifier
            .fillMaxHeight()
            .width(72.dp)
            .onSizeChanged { trackH = it.height }
            .graphicsLayer { this.alpha = alpha }
            .pointerInput(rows.size) {
                detectVerticalDragGestures(
                    onDragStart = { off ->
                        dragging = true
                        frac = (off.y / size.height).coerceIn(0f, 1f)
                        val t = (frac * rows.lastIndex).toInt().coerceIn(0, rows.lastIndex)
                        scope.launch { gridState.scrollToItem(t) }
                    },
                    onDragEnd = { dragging = false },
                    onDragCancel = { dragging = false },
                ) { change, _ ->
                    frac = (change.position.y / size.height).coerceIn(0f, 1f)
                    val t = (frac * rows.lastIndex).toInt().coerceIn(0, rows.lastIndex)
                    scope.launch { gridState.scrollToItem(t) }
                    change.consume()
                }
            },
    ) {
        // month labels down the rail, thinned so they never overlap
        var lastY = -1e9f
        for (m in marks) {
            val y = m.frac * (trackH - handlePx)
            if (y - lastY < labelStepPx) continue
            lastY = y
            Text(
                m.short,
                color = Color(0xFFB7BBB2),
                fontSize = 11.sp,
                modifier = Modifier
                    .align(Alignment.TopEnd)
                    .offset { IntOffset(0, y.toInt()) }
                    .padding(end = 10.dp),
            )
        }
        // handle — position read in the LAYOUT phase so grid scrolling
        // moves it without recomposing the scrubber
        fun handleY(): Int {
            val pf = if (dragging) frac
            else if (rows.lastIndex > 0) gridState.firstVisibleItemIndex.toFloat() / rows.lastIndex
            else 0f
            return (pf * (trackH - handlePx)).toInt().coerceAtLeast(0)
        }
        Box(
            Modifier
                .align(Alignment.TopEnd)
                .offset { IntOffset(0, handleY()) }
                .padding(end = 4.dp)
                .size(44.dp)
                .background(Color(0xFF3A3D39), androidx.compose.foundation.shape.CircleShape),
            contentAlignment = Alignment.Center,
        ) {
            Text("⇅", color = Color.White, fontSize = 18.sp)
        }
        // month bubble while dragging
        if (dragging) {
            val label = monthAtFrac(frac)
            if (label.isNotEmpty()) {
                Text(
                    label,
                    color = Color.White,
                    fontSize = 14.sp,
                    modifier = Modifier
                        .align(Alignment.TopEnd)
                        .offset {
                            val y = (frac * (trackH - handlePx)).toInt().coerceAtLeast(0)
                            IntOffset(-52.dp.roundToPx(), (y + 4).coerceAtLeast(0))
                        }
                        .background(Color(0xF2222522), RoundedCornerShape(14.dp))
                        .padding(horizontal = 14.dp, vertical = 8.dp),
                )
            }
        }
    }
}

// thumbRequest builds the ONE canonical request shape for a shot's
// thumbnail — cells, filmstrip and preloaders must all use it so Coil's
// cache keys line up and a preloaded tile composes with zero work
private fun thumbRequest(
    ctx: android.content.Context, api: Api, id: String, orientC: Char,
): ImageRequest =
    ImageRequest.Builder(ctx)
        // stable URL: Coil's disk cache then persists thumbs across app
        // launches (the old &rt= buster forced cold reloads every open)
        .data(api.thumbUrl(id, orientC))
        .size(256)
        .build()

// display image for the viewer. the whole jpeg is already downloaded (engine
// window); the stall on a fast swipe was DECODING a 26MP frame each time. at
// .size(4096) Coil can't downsample and decodes full-res (~100MB bitmap, so
// the 30%-heap memory cache couldn't even hold two). 1536 lands inSampleSize=4
// on a 26MP jpeg — ~16x cheaper to decode, dozens fit warm, and it's still
// sharp fit to a ~1344px screen. pinch-zoom swaps in the full-res overlay.
// the viewer AND the decode-ahead preloader must build it identically so a
// warmed frame composes straight from the memory cache.
const val displaySize = 1536

private fun displayRequest(
    ctx: android.content.Context, api: Api, id: String, retry: Int = 0,
): ImageRequest =
    ImageRequest.Builder(ctx)
        .data(api.imageUrl(id) + if (retry > 0) "&r=$retry" else "")
        .size(displaySize)
        .diskCachePolicy(frameDiskCache(api))
        .build()

/**
 * Whether full frames go through Coil's disk cache. Not from an engine on this
 * device: it already holds them on local storage, and at ~16 MB a frame
 * thirty-odd viewed frames flushed the whole thumbnail cache the disk cache
 * exists for. A remote host's frames still cache — there the network is the
 * cost.
 */
private fun frameDiskCache(api: Api): coil.request.CachePolicy =
    if (api.isLocal) coil.request.CachePolicy.DISABLED else coil.request.CachePolicy.ENABLED

private suspend fun setDecision(
    api: Api,
    decisions: androidx.compose.runtime.MutableState<MutableMap<String, String>>,
    id: String, value: String,
) {
    val next = decisions.value.toMutableMap()
    if (value.isEmpty()) next.remove(id) else next[id] = value
    decisions.value = next
    runCatching { api.decide(id, value) }
}

@Composable
private fun CullButton(label: String, color: Color, active: Boolean, onClick: () -> Unit) {
    Text(
        label,
        color = if (active) Color.Black else color,
        modifier = Modifier
            .background(if (active) color else Color.Transparent)
            .clickable(onClick = onClick)
            .padding(horizontal = 28.dp, vertical = 12.dp),
    )
}

@Composable
private fun VideoPlayer(api: Api, shot: Shot, active: Boolean) {
    val context = LocalContext.current
    if (!active) {
        // a neighbor page building a player would open a competing camera
        // stream and steal the session from the video actually playing —
        // show the cached poster instead until this page is current
        Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            val poster by produceState(initialValue = Posters.fromMemory(shot), shot.id) {
                if (value == null) {
                    value = withContext(Dispatchers.IO) { Posters.cached(context, shot) }
                }
            }
            if (poster != null) {
                AsyncImage(
                    model = poster,
                    contentDescription = shot.base,
                    modifier = Modifier.fillMaxSize(),
                    contentScale = ContentScale.Fit,
                )
            } else {
                Text("video", color = Dim)
            }
        }
        return
    }
    MpvPlayer(api, shot, Modifier.fillMaxSize())
}
