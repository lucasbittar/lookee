package com.lookee.tv.ui.player

import com.lookee.tv.data.DiscoverItem

/**
 * What the player plays. [path] is a file on the drive or the core's loopback stream URL.
 * Progress is saved under [path] (the key Continue Watching resumes from).
 */
data class PlayItem(
    val path: String,
    val title: String,
    /** The line above the title: "Doctor Who · Season 1 · Episode 3", a lesson's folder, a year. */
    val subtitle: String = "",
    val titleId: Long = 0,
    /** An episode's numbers, for the subtitle search (0 for films and lessons). */
    val season: Int = 0,
    val episode: Int = 0,
    /** A stream from Discover: its TMDB title and kind ("movie"/"tv"), and the torrent's file. */
    val tmdbId: Long = 0,
    val kind: String = "",
    val streamFile: String = "",
    /** An episode streamed from Discover: its show, for "Up next" (its streams page). */
    val show: DiscoverItem? = null,
    val startMs: Long = 0,
    /** A torrent stream: the player owns it and stops it (deleting its pieces) when it closes. */
    val stream: Boolean = false,
    /**
     * A disc rip ("dvd", "bluray", "iso"; "" lets the core tell): the core serves its main
     * title and the player plays that, while progress stays keyed to [path].
     */
    val disc: String? = null,
    /** Played when this one ends, or from the "Next" button. */
    val next: PlayItem? = null,
) {
    val source: String
        get() = when {
            stream -> "Streaming"
            disc == "dvd" -> "DVD rip"
            disc == "bluray" -> "Blu-ray rip"
            disc == "iso" -> "Disc image"
            else -> "On your drive"
        }
}

/** The disc kind for a saved path (Continue Watching): folders and images are disc rips. */
fun discKindOf(path: String): String? = when {
    path.endsWith(".iso", ignoreCase = true) -> "iso"
    java.io.File(path).isDirectory -> ""
    else -> null
}

/** Builds a chain where each item's [PlayItem.next] is the following one. */
fun chain(items: List<PlayItem>): PlayItem? =
    items.foldRight(null as PlayItem?) { item, next -> item.copy(next = next) }
