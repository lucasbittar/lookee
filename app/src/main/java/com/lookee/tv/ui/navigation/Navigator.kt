package com.lookee.tv.ui.navigation

import com.lookee.tv.ui.player.PlayItem
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.ViewModelStoreOwner
import com.lookee.tv.data.DiscoverItem
import com.lookee.tv.data.EpisodeAt
import com.lookee.tv.data.TorrentResult

/** Screens pushed over the tabs. They hide the top navigation; Back pops them. */
sealed interface Route {
    data class Details(val titleId: Long) : Route
    /** A title's streams; for a show, opened on [at] when given (else where you left off). */
    data class Sources(val item: DiscoverItem, val at: EpisodeAt? = null) : Route

    /** A stream starting. For an episode: its numbers, its name and the show, for the player's "Up next". */
    data class Buffering(
        val title: String,
        val result: TorrentResult,
        val tmdbId: Long = 0,
        val kind: String = "",
        val season: Int = 0,
        val episode: Int = 0,
        val episodeName: String = "",
        val show: DiscoverItem? = null,
    ) : Route
    data object AddFolder : Route
    data class Player(val item: PlayItem) : Route
}

/** How a toast reads: a plain note, work under way, work finished, or a problem. */
enum class ToastKind { Info, Working, Done, Problem }

/** [id] makes a repeat of the same text show again. */
data class Toast(val text: String, val kind: ToastKind, val id: Long)

/** A tiny back stack. The tab screens stay composed underneath, so focus returns to where it was. */
class Navigator {
    val stack = mutableStateListOf<Route>()
    var selectTab: (Destination) -> Unit = {}

    /** A short message shown at the bottom of the screen for a few seconds. */
    var message by mutableStateOf<Toast?>(null)
        private set
    private var nextId = 0L

    fun toast(text: String, kind: ToastKind = ToastKind.Info) {
        message = Toast(text, kind, nextId++)
    }

    fun clearMessage() {
        message = null
    }

    // Each pushed screen keeps its ViewModels while it is on the stack and drops them when it
    // leaves. With the activity's store they lived for the whole session: a torrent opened a
    // second time got its old buffering screen back (already handed to the player, so it never
    // played again), and a title's sources page kept its first search forever.
    private val stores = java.util.IdentityHashMap<Route, ViewModelStore>()

    /** The ViewModel store of a route on the stack. */
    fun storeOwner(route: Route): ViewModelStoreOwner {
        val store = stores.getOrPut(route) { ViewModelStore() }
        return object : ViewModelStoreOwner {
            override val viewModelStore = store
        }
    }

    private fun release(route: Route) {
        if (stack.none { it === route }) stores.remove(route)?.clear()
    }

    fun push(route: Route) {
        stack.add(route)
    }

    fun pop(): Boolean {
        if (stack.isEmpty()) return false
        release(stack.removeAt(stack.lastIndex))
        return true
    }

    /** Replaces the top route (Details after a Fix Match merge, for example). */
    fun replace(route: Route) {
        if (stack.isEmpty()) {
            stack.add(route)
            return
        }
        val old = stack[stack.lastIndex]
        stack[stack.lastIndex] = route
        release(old)
    }

    fun goToTab(dest: Destination) {
        val gone = stack.toList()
        stack.clear()
        gone.forEach(::release)
        selectTab(dest)
    }
}

val LocalNavigator = staticCompositionLocalOf { Navigator() }
