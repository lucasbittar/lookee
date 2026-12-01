package com.lookee.tv.ui.discover

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.focusGroup
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.withFrameNanos
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.ExperimentalComposeUiApi
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusProperties
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.lifecycle.ViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.viewModelScope
import androidx.lifecycle.viewmodel.compose.viewModel
import androidx.tv.material3.MaterialTheme
import androidx.tv.material3.Text
import com.lookee.tv.LookeeApp
import com.lookee.tv.data.Codes
import com.lookee.tv.data.DiscoverItem
import com.lookee.tv.data.EpisodeAt
import com.lookee.tv.data.GoCoreBridge
import com.lookee.tv.data.GuideEpisode
import com.lookee.tv.data.LookeeException
import com.lookee.tv.data.ShowGuide
import com.lookee.tv.data.Tier
import com.lookee.tv.data.TorrentResult
import com.lookee.tv.ui.components.Alert
import com.lookee.tv.ui.components.ButtonStyle
import com.lookee.tv.ui.components.LookeeButton
import com.lookee.tv.ui.components.MediaSurface
import com.lookee.tv.ui.navigation.LocalNavigator
import com.lookee.tv.ui.navigation.Route
import com.lookee.tv.ui.theme.CategoryGlow
import com.lookee.tv.ui.theme.CategoryLook
import com.lookee.tv.ui.theme.JetBrainsMono
import com.lookee.tv.ui.theme.LookeeColors
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch

private val violet = CategoryLook.Discover.tint

/** Browsing episodes: the streams follow the focused one after this pause, so scrolling past doesn't search. */
private const val FOCUS_SETTLE_MS = 350L

/**
 * A show's streams, by episode. The fast sources (EZTV) are asked once for the whole show and
 * sorted into episodes here; the slower ones (add-ons) are asked per episode as one is picked.
 */
data class ShowSourcesState(
    val guide: ShowGuide? = null,
    val season: Int = 0,
    val episodes: List<GuideEpisode> = emptyList(),
    val episode: Int = 0,
    /** The episode focus starts on (the guide's start, or the one asked for). */
    val opening: Int = 0,
    /** Every torrent the fast sources have for the show. */
    val showMain: List<TorrentResult> = emptyList(),
    val showMainLoading: Boolean = true,
    /** The slower sources' torrents for the selected episode. */
    val more: List<TorrentResult> = emptyList(),
    val moreLoading: Boolean = false,
    val warnings: List<String> = emptyList(),
    val noSources: Boolean = false,
    val error: String? = null,
) {
    val selected: GuideEpisode? get() = episodes.firstOrNull { it.episode == episode }

    /** The selected episode's streams: the fast sources' (episodes, then packs), then the rest. */
    val results: List<TorrentResult>
        get() = mergeTorrents(mainFor(season, episode), more)

    fun mainFor(season: Int, episode: Int): List<TorrentResult> =
        showMain.filter { it.holds(season, episode) }.sortedBy { it.isPack }

    /** How many single-episode torrents the fast sources have for it. */
    fun countFor(season: Int, episode: Int): Int = showMain.count { it.holds(season, episode) && !it.isPack }

    /** Watched as far as the core knows: up to the last episode streamed (finished or not). */
    fun watched(ep: GuideEpisode): Boolean {
        val last = guide?.last ?: return false
        val before = ep.season < last.season || (ep.season == last.season && ep.episode < last.episode)
        val it = ep.season == last.season && ep.episode == last.episode
        return before || (it && last.finished)
    }
}

class ShowSourcesViewModel(private val show: DiscoverItem, at: EpisodeAt?, private val core: GoCoreBridge) : ViewModel() {
    private val _state = MutableStateFlow(ShowSourcesState())
    val state: StateFlow<ShowSourcesState> = _state
    private var seasonJob: Job? = null
    private var moreJob: Job? = null

    init {
        viewModelScope.launch {
            try {
                val r = core.searchTorrents("tv", show.id, 0, 0, Tier.MAIN)
                _state.value = _state.value.copy(showMain = r.results, showMainLoading = false, warnings = r.warnings)
            } catch (e: LookeeException) {
                _state.value = _state.value.copy(showMainLoading = false, noSources = e.code == Codes.NO_TORRENT_SOURCES)
            }
        }
        viewModelScope.launch {
            try {
                val guide = core.showGuide(show.id)
                _state.value = _state.value.copy(guide = guide)
                val start = at ?: guide.start
                selectSeason(start.season, start.episode)
            } catch (e: LookeeException) {
                _state.value = _state.value.copy(error = e.message)
            }
        }
    }

    /** Opens a season, on [episode] or its first aired one. */
    fun selectSeason(season: Int, episode: Int? = null) {
        seasonJob?.cancel()
        seasonJob = viewModelScope.launch {
            _state.value = _state.value.copy(season = season, episodes = emptyList(), episode = 0, more = emptyList())
            val eps = try {
                core.seasonEpisodes(show.id, season)
            } catch (e: LookeeException) {
                _state.value = _state.value.copy(error = e.message)
                return@launch
            }
            val pick = episode?.takeIf { e -> eps.any { it.episode == e } }
                ?: eps.firstOrNull { it.aired }?.episode
                ?: eps.firstOrNull()?.episode
                ?: return@launch
            _state.value = _state.value.copy(episodes = eps, opening = pick)
            selectEpisode(pick, settle = false)
        }
    }

    /** Lists an episode's streams; [settle] waits a moment first (focus passing over it). */
    fun selectEpisode(episode: Int, settle: Boolean = true) {
        if (episode == _state.value.episode && (_state.value.moreLoading || _state.value.more.isNotEmpty())) return
        _state.value = _state.value.copy(episode = episode, more = emptyList(), moreLoading = true)
        moreJob?.cancel()
        val season = _state.value.season
        moreJob = viewModelScope.launch {
            if (settle) delay(FOCUS_SETTLE_MS)
            if (_state.value.selected?.aired == false) {
                _state.value = _state.value.copy(moreLoading = false)
                return@launch
            }
            val more = try {
                core.searchTorrents("tv", show.id, season, episode, Tier.EXTRA)
            } catch (e: LookeeException) {
                null
            }
            if (_state.value.season != season || _state.value.episode != episode) return@launch
            _state.value = _state.value.copy(
                more = more?.results.orEmpty(),
                moreLoading = false,
                warnings = (_state.value.warnings + more?.warnings.orEmpty()).distinct(),
            )
        }
    }

    /** Picking a stream marks the episode as the one you're on (not finished: the player says when). */
    fun picked() {
        val s = _state.value
        if (s.season > 0 && s.episode > 0) viewModelScope.launch { runCatching { core.rememberEpisode(show.id, s.season, s.episode, finished = false) } }
    }

    override fun onCleared() {
        core.cancelSearches()
    }
}

@OptIn(ExperimentalComposeUiApi::class)
@Composable
fun ShowSourcesScreen(show: DiscoverItem, at: EpisodeAt?) {
    val app = LookeeApp.from(LocalContext.current)
    val vm = viewModel(key = "show-sources-${show.id}") { ShowSourcesViewModel(show, at, app.core) }
    val state by vm.state.collectAsStateWithLifecycle()
    val nav = LocalNavigator.current
    // The selected episode's row: focus starts there, and comes back there from the player
    // (entering the screen would otherwise land on the first row, and select episode 1).
    val current = remember { FocusRequester() }
    var currentAttached by remember { mutableStateOf(false) }
    val firstStream = remember { FocusRequester() }
    val episodeList = rememberLazyListState()
    LaunchedEffect(state.episodes, state.opening) {
        val i = state.episodes.indexOfFirst { it.episode == state.opening }
        if (i >= 0) {
            episodeList.scrollToItem(maxOf(0, i - 2))
            withFrameNanos { }
            runCatching { current.requestFocus() }
        }
    }
    val guide = state.guide
    val sel = state.selected

    Box(
        Modifier
            .fillMaxSize()
            .focusProperties { enter = { if (currentAttached) current else FocusRequester.Default } }
            .focusGroup(),
    ) {
        CategoryGlow(CategoryLook.Discover, Offset(200f, 300f))
        Row(Modifier.fillMaxSize().padding(start = 48.dp, end = 48.dp, top = 28.dp), horizontalArrangement = Arrangement.spacedBy(32.dp)) {
            Column(Modifier.width(330.dp).fillMaxHeight(), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text("Discover  ›  ${show.title}", style = MaterialTheme.typography.bodySmall, color = LookeeColors.Muted, maxLines = 1, overflow = TextOverflow.Ellipsis)
                Text(show.title, style = MaterialTheme.typography.headlineLarge, color = LookeeColors.Text, maxLines = 1, overflow = TextOverflow.Ellipsis)
                val seasons = guide?.seasons.orEmpty()
                Text(
                    listOfNotNull(show.year.takeIf { it > 0 }?.toString(), seasons.size.takeIf { it > 0 }?.let { "$it season${if (it == 1) "" else "s"}" }).joinToString(" · "),
                    style = MaterialTheme.typography.bodyMedium,
                    color = LookeeColors.Muted,
                )
                if (seasons.size > 1) {
                    LazyRow(horizontalArrangement = Arrangement.spacedBy(8.dp), contentPadding = PaddingValues(vertical = 4.dp)) {
                        items(seasons, key = { it.number }) { s ->
                            LookeeButton(
                                "Season ${s.number}",
                                onClick = { if (s.number != state.season) vm.selectSeason(s.number) },
                                style = if (s.number == state.season) ButtonStyle.Primary else ButtonStyle.Quiet,
                            )
                        }
                    }
                }
                when {
                    state.error != null && guide == null -> Alert(state.error!!)
                    state.episodes.isEmpty() -> Text("Loading episodes…", style = MaterialTheme.typography.bodyMedium, color = LookeeColors.Muted)
                }
                LazyColumn(state = episodeList, verticalArrangement = Arrangement.spacedBy(6.dp), contentPadding = PaddingValues(top = 4.dp, bottom = 40.dp)) {
                    items(state.episodes, key = { "${it.season}x${it.episode}" }) { ep ->
                        val isCurrent = ep.episode == state.episode
                        if (isCurrent) {
                            DisposableEffect(Unit) {
                                currentAttached = true
                                onDispose { currentAttached = false }
                            }
                        }
                        EpisodeItem(
                            ep = ep,
                            selected = ep.episode == state.episode,
                            watched = state.watched(ep),
                            count = if (state.showMainLoading) null else state.countFor(ep.season, ep.episode),
                            modifier = if (isCurrent) Modifier.focusRequester(current) else Modifier,
                            onFocus = { vm.selectEpisode(ep.episode) },
                            onClick = {
                                vm.selectEpisode(ep.episode, settle = false)
                                runCatching { firstStream.requestFocus() }
                            },
                        )
                    }
                }
            }
            Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween, verticalAlignment = Alignment.Bottom) {
                    Text("Choose a stream", style = MaterialTheme.typography.headlineLarge, color = LookeeColors.Text)
                    Text("Fast sources first · most seeded first", style = MaterialTheme.typography.bodySmall, color = LookeeColors.Muted)
                }
                if (sel != null) {
                    Text(
                        "S%02dE%02d".format(sel.season, sel.episode) + sel.name.takeIf { it.isNotEmpty() }?.let { " · $it" }.orEmpty(),
                        style = MaterialTheme.typography.titleMedium,
                        color = Color(0xFFB9A2F7),
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
                when {
                    sel == null -> {}
                    !sel.aired -> Alert(
                        "This episode airs ${sel.airDate.ifEmpty { "later" }}. Nothing to stream yet.",
                        tone = com.lookee.tv.ui.components.Tone.Muted,
                    )
                    else -> StreamList(
                        results = state.results,
                        loading = state.showMainLoading,
                        moreLoading = state.moreLoading,
                        noSources = state.noSources,
                        error = null,
                        warnings = state.warnings,
                        emptyText = "No streams found for this episode.",
                        first = firstStream,
                    ) { r ->
                        vm.picked()
                        nav.push(
                            Route.Buffering(
                                title = show.title,
                                result = r,
                                tmdbId = show.id,
                                kind = "tv",
                                season = sel.season,
                                episode = sel.episode,
                                episodeName = sel.name,
                                show = show,
                            ),
                        )
                    }
                }
            }
        }
    }
}

/** One episode in the list: its number, name and how many streams the fast sources have. */
@Composable
private fun EpisodeItem(
    ep: GuideEpisode,
    selected: Boolean,
    watched: Boolean,
    count: Int?,
    modifier: Modifier,
    onFocus: () -> Unit,
    onClick: () -> Unit,
) {
    var focused by remember { mutableStateOf(false) }
    MediaSurface(
        onClick = onClick,
        modifier = modifier.fillMaxWidth().onFocusChanged {
            if (it.isFocused && !focused) onFocus()
            focused = it.isFocused
        },
        shape = RoundedCornerShape(10.dp),
        focusedScale = 1.02f,
    ) {
        Row(
            Modifier
                .fillMaxWidth()
                .background(if (selected) violet.copy(alpha = 0.16f) else Color.Transparent)
                .padding(horizontal = 12.dp, vertical = 9.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Text(
                if (watched) "✓" else ep.episode.toString(),
                fontFamily = JetBrainsMono,
                fontSize = 13.sp,
                color = if (watched) LookeeColors.Ok else if (selected) Color(0xFFB9A2F7) else LookeeColors.Muted,
                modifier = Modifier.width(22.dp),
            )
            Text(
                ep.name.ifEmpty { "Episode ${ep.episode}" },
                style = MaterialTheme.typography.bodyMedium,
                color = if (!ep.aired) LookeeColors.Muted else LookeeColors.Text,
                fontWeight = if (selected) FontWeight.Bold else FontWeight.Normal,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            when {
                !ep.aired -> Text("Soon", style = MaterialTheme.typography.bodySmall, color = LookeeColors.Muted)
                count != null && count > 0 -> Text(
                    count.toString(),
                    fontFamily = JetBrainsMono,
                    fontSize = 12.sp,
                    color = Color(0xFFC9CED6),
                    modifier = Modifier.clip(RoundedCornerShape(50)).background(LookeeColors.Line).padding(horizontal = 8.dp, vertical = 2.dp),
                )
            }
        }
    }
}
