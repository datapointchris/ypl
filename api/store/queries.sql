-- name: UpsertTrackSource :exec
INSERT INTO track_sources (source, label, description)
VALUES (?, ?, ?)
ON CONFLICT (source) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: SeedVideo :exec
-- Writes every column of a video, which is how a test sets one up. Nothing the
-- server runs calls it: a caller holding some of a video's columns would
-- overwrite the rest.
INSERT INTO videos (
    video_id, title, channel_title, duration_seconds, description, upload_date, is_unavailable, enriched_ts
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (video_id) DO UPDATE SET
    title = excluded.title,
    channel_title = excluded.channel_title,
    duration_seconds = excluded.duration_seconds,
    description = excluded.description,
    upload_date = excluded.upload_date,
    is_unavailable = excluded.is_unavailable,
    enriched_ts = excluded.enriched_ts;

-- name: GetVideo :one
SELECT
    video_id,
    title,
    channel_title,
    duration_seconds,
    description,
    upload_date,
    is_unavailable,
    enriched_ts
FROM videos
WHERE video_id = ?;

-- name: DeleteTracks :exec
DELETE FROM tracks
WHERE video_id = ?;

-- name: InsertTrack :exec
INSERT INTO tracks (video_id, position, start_seconds, end_seconds, artist, title, raw_text, source)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListTracks :many
SELECT
    track_id,
    video_id,
    position,
    start_seconds,
    end_seconds,
    artist,
    title,
    raw_text,
    source
FROM tracks
WHERE video_id = ?
ORDER BY position;

-- name: ListTrackTexts :many
-- Every stored track's text as it was read, and the artist and title parsed
-- from it, a video's tracks together and in order.
SELECT
    track_id,
    video_id,
    artist,
    title,
    raw_text,
    source
FROM tracks
ORDER BY video_id, position;

-- name: SetTrackArtistAndTitle :exec
UPDATE tracks SET artist = sqlc.narg(artist), title = sqlc.arg(title)
WHERE track_id = sqlc.arg(track_id);

-- name: UpsertEnrichFailure :exec
INSERT INTO enrich_failures (video_id, attempted_ts, reason, attempts, retry_ts)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (video_id) DO UPDATE SET
    attempted_ts = excluded.attempted_ts,
    reason = excluded.reason,
    attempts = excluded.attempts,
    retry_ts = excluded.retry_ts;

-- name: GetEnrichFailure :one
SELECT
    video_id,
    attempted_ts,
    reason,
    attempts,
    retry_ts
FROM enrich_failures
WHERE video_id = ?;

-- name: DeleteEnrichFailure :exec
DELETE FROM enrich_failures
WHERE video_id = ?;

-- name: ListEnrichFailuresHeld :many
-- Every video enrichment has stopped reading, with why and when it last tried,
-- the most recently tried first. A retry_ts of NULL is what stops the reading,
-- and reaching it takes either YouTube answering that no signed-out read will
-- return the video or enough reads that stored no tracklist.
SELECT
    video_id,
    attempted_ts,
    reason,
    attempts,
    retry_ts
FROM enrich_failures
WHERE retry_ts IS NULL
ORDER BY attempted_ts DESC;

-- name: ForgetReadsOfEnrichFailuresHeld :execrows
-- Forgets that a read reached each video enrichment has stopped reading. The
-- queue passes over a video a read has reached that carries no mark, so this is
-- half of putting one back and ClearEnrichFailuresHeld is the other.
UPDATE videos SET enriched_ts = NULL
WHERE video_id IN (SELECT video_id FROM enrich_failures WHERE retry_ts IS NULL);

-- name: ClearEnrichFailuresHeld :execrows
-- Puts every video enrichment has stopped reading back in its queue, counting
-- its reads from nothing again.
DELETE FROM enrich_failures
WHERE retry_ts IS NULL;

-- name: ListVideosToEnrich :many
-- The videos some playlist holds that play, that hold no track, and that are
-- due a read, the ones a playlist gained latest first. A video is due when no
-- read has reached it or when the mark from its last read says to read it again
-- by now. A mark whose retry_ts is NULL holds its video back until someone
-- clears it.
--
-- The tracks are what says a video is done, rather than enriched_ts, so a video
-- whose tracklist was posted after it was is read again, and a video carrying
-- tracks from somewhere other than a read is left alone.
SELECT v.video_id
FROM videos AS v
INNER JOIN playlist_entries AS pe ON v.video_id = pe.video_id
LEFT JOIN enrich_failures AS f ON v.video_id = f.video_id
WHERE
    v.is_unavailable = 0
    AND NOT EXISTS (SELECT 1 FROM tracks AS t WHERE t.video_id = v.video_id)
    AND (
        (v.enriched_ts IS NULL AND f.video_id IS NULL)
        OR f.retry_ts <= sqlc.arg(now)
    )
GROUP BY v.video_id
ORDER BY max(pe.entry_id) DESC
LIMIT sqlc.arg(max_videos);

-- name: SetVideoEnrichment :execrows
-- Stores what a full read of a video reports that a playlist read does not, and
-- when enrichment read it. A read that reports no length keeps the one the
-- store holds.
UPDATE videos SET
    duration_seconds = coalesce(sqlc.narg(duration_seconds), duration_seconds),
    description = sqlc.arg(description),
    upload_date = sqlc.narg(upload_date),
    enriched_ts = sqlc.arg(enriched_ts)
WHERE video_id = sqlc.arg(video_id);

-- name: ListVideosWithoutLength :many
-- At most max_rows of the videos some playlist holds that play and that the
-- store holds no length for, the ones a playlist gained latest first. A video
-- no playlist holds is left out: no playlist read reaches it to mark it
-- unavailable once YouTube deletes it, so it would be asked for on every run.
-- A video YouTube reports no length for, a live or upcoming stream, is asked
-- for on every run until it has one.
SELECT v.video_id
FROM videos AS v
INNER JOIN playlist_entries AS pe ON v.video_id = pe.video_id
WHERE v.duration_seconds IS NULL AND v.is_unavailable = 0
GROUP BY v.video_id
ORDER BY max(pe.entry_id) DESC
LIMIT sqlc.arg(max_rows);

-- name: SetVideoLength :exec
-- Stores the length of a video the store holds none for.
UPDATE videos SET duration_seconds = sqlc.arg(duration_seconds)
WHERE video_id = sqlc.arg(video_id) AND duration_seconds IS NULL;

-- name: CountVideos :one
SELECT count(*) FROM videos;

-- name: ListVideoAvailability :many
-- Each of video_ids the store holds, and whether it is unavailable.
SELECT
    video_id,
    is_unavailable
FROM videos
WHERE video_id IN (sqlc.slice(video_ids));

-- name: CountTracks :one
SELECT count(*) FROM tracks;

-- name: CountEnrichFailures :one
SELECT count(*) FROM enrich_failures;

-- name: UpsertAvailableVideo :exec
-- Sets what a playlist read reports for a video that plays, and leaves every
-- column enrichment writes as it is.
INSERT INTO videos (video_id, title, channel_title, is_unavailable)
VALUES (?, ?, ?, 0)
ON CONFLICT (video_id) DO UPDATE SET
    title = excluded.title,
    channel_title = excluded.channel_title,
    is_unavailable = 0;

-- name: UpsertUnavailableVideo :exec
-- Records a video a playlist read reports private or deleted. A stored video
-- keeps its title and channel, which YouTube no longer reports.
INSERT INTO videos (video_id, title, channel_title, is_unavailable)
VALUES (?, ?, '', 1)
ON CONFLICT (video_id) DO UPDATE SET
    is_unavailable = 1;

-- name: UpsertPlaylist :exec
INSERT INTO playlists (playlist_id, title, description, privacy)
VALUES (?, ?, ?, ?)
ON CONFLICT (playlist_id) DO UPDATE SET
    title = excluded.title,
    description = excluded.description,
    privacy = excluded.privacy;

-- name: UpdatePlaylistDetails :execrows
-- Sets a stored playlist's title and description, and changes nothing when no
-- playlist has the id.
UPDATE playlists SET
    title = sqlc.arg(title),
    description = sqlc.arg(description)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: UpsertPlaylistPrivacy :exec
INSERT INTO playlist_privacies (privacy, label, description)
VALUES (?, ?, ?)
ON CONFLICT (privacy) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: GetPlaylist :one
SELECT
    playlist_id,
    title,
    description,
    privacy,
    revision,
    sort,
    unanswered_write_id,
    refused_write_id
FROM playlists
WHERE playlist_id = ?;

-- name: ListPlaylistIDs :many
SELECT playlist_id FROM playlists
ORDER BY playlist_id;

-- name: ListVideoReferences :many
-- Every stored video by the two things a request can name it with.
SELECT
    video_id,
    title
FROM videos
ORDER BY video_id;

-- name: ListPlaylistReferences :many
-- Every stored playlist by the two things a request can name it with.
SELECT
    playlist_id,
    title
FROM playlists
ORDER BY playlist_id;

-- name: DeletePlaylist :exec
DELETE FROM playlists
WHERE playlist_id = ?;

-- name: GetPlaylistState :one
-- The revision of the server's order of a playlist, how YouTube orders it, the
-- push write whose answer was lost, and the push write YouTube refused.
SELECT
    revision,
    sort,
    unanswered_write_id,
    refused_write_id
FROM playlists
WHERE playlist_id = ?;

-- name: BumpRevision :execrows
-- Counts a change to the server's order of a playlist, and changes nothing
-- unless the playlist is at revision.
UPDATE playlists SET revision = revision + 1
WHERE playlist_id = sqlc.arg(playlist_id) AND revision = sqlc.arg(revision);

-- name: SetPlaylistReadTs :exec
-- Records when a sync took up a read of a playlist's items, whatever the read
-- did.
UPDATE playlists SET read_ts = sqlc.arg(read_ts)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: SetPlaylistReadCount :exec
-- Records the count the listing gave a playlist before a read of it that
-- merged.
UPDATE playlists SET read_item_count = sqlc.arg(read_item_count)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: ListPlaylistReads :many
-- Every playlist with when its items were last read and the listing's count
-- then, those never read first and then the one read longest ago.
SELECT
    playlist_id,
    read_ts,
    read_item_count
FROM playlists
ORDER BY read_ts IS NOT NULL, read_ts, playlist_id;

-- name: CountPlaylistPages :one
-- How many playlists the store holds, and how many pages of 50 a read of every
-- one's items takes, an empty playlist taking one.
SELECT
    CAST(count(*) AS INTEGER) AS playlists,
    CAST(coalesce(sum(max(1, (counted.entries + 49) / 50)), 0) AS INTEGER) AS pages
FROM (
    SELECT count(pe.entry_id) AS entries
    FROM playlists AS p
    LEFT JOIN playlist_entries AS pe ON p.playlist_id = pe.playlist_id
    GROUP BY p.playlist_id
) AS counted;

-- name: SetPlaylistSort :exec
UPDATE playlists SET sort = sqlc.arg(sort)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: SetUnansweredWrite :exec
UPDATE playlists SET unanswered_write_id = sqlc.narg(unanswered_write_id)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: SetRefusedWrite :exec
UPDATE playlists SET refused_write_id = sqlc.narg(refused_write_id)
WHERE playlist_id = sqlc.arg(playlist_id);

-- name: UpsertPlaylistSort :exec
INSERT INTO playlist_sorts (sort, label, description)
VALUES (?, ?, ?)
ON CONFLICT (sort) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: ListEntries :many
-- The server's order of a playlist.
SELECT
    entry_id,
    video_id,
    item_id
FROM playlist_entries
WHERE playlist_id = ?
ORDER BY position;

-- name: DeleteEntries :exec
DELETE FROM playlist_entries
WHERE playlist_id = ?;

-- name: InsertEntry :exec
-- Inserts an entry under entry_id, or under a new id when entry_id is NULL.
INSERT INTO playlist_entries (entry_id, playlist_id, position, video_id, item_id)
VALUES (sqlc.narg(entry_id), sqlc.arg(playlist_id), sqlc.arg(position), sqlc.arg(video_id), sqlc.narg(item_id));

-- name: SetEntryItem :execrows
-- Records the YouTube item an entry is held in, and changes nothing when no
-- entry has the id.
UPDATE playlist_entries SET item_id = sqlc.arg(item_id)
WHERE entry_id = sqlc.arg(entry_id);

-- name: ListBaseItems :many
-- What YouTube held of a playlist after the server last read it, with each push
-- write YouTube answered since.
SELECT
    item_id,
    video_id,
    is_placed
FROM base_items
WHERE playlist_id = ?
ORDER BY position;

-- name: DeleteBaseSpan :exec
-- Deletes a playlist's base items from from_position up to, and not
-- including, to_position.
DELETE FROM base_items
WHERE playlist_id = sqlc.arg(playlist_id) AND position >= sqlc.arg(from_position) AND position < sqlc.arg(to_position);

-- name: ParkBaseTail :exec
-- Moves a playlist's base items from from_position on to negative positions,
-- each its own, in reverse order. SQLite checks UNIQUE (playlist_id, position)
-- row by row, so shifting the items in place could collide midway.
UPDATE base_items SET position = -1 - position
WHERE playlist_id = sqlc.arg(playlist_id) AND position >= sqlc.arg(from_position);

-- name: PlaceParkedBaseTail :exec
-- Moves the base items ParkBaseTail parked back to their positions, each moved
-- by shift.
UPDATE base_items SET position = CAST(sqlc.arg(shift) AS INTEGER) - 1 - position
WHERE playlist_id = sqlc.arg(playlist_id) AND position < 0;

-- name: InsertBaseItem :exec
INSERT INTO base_items (item_id, playlist_id, position, video_id, is_placed)
VALUES (?, ?, ?, ?, ?);

-- name: UpsertSyncOutcome :exec
INSERT INTO sync_outcomes (outcome, label, description)
VALUES (?, ?, ?)
ON CONFLICT (outcome) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: UpsertSyncStage :exec
INSERT INTO sync_stages (stage, description)
VALUES (?, ?)
ON CONFLICT (stage) DO UPDATE SET description = excluded.description;

-- name: InsertSyncRun :one
INSERT INTO sync_runs (
    started_ts, finished_ts, quota_date, outcome, playlists, playlists_deleted, playlists_skipped,
    playlists_deferred, items_added, items_removed, requests, units, writes, write_units,
    video_reads, videos_enriched, tracks_found, videos_unreadable, is_rate_limited,
    is_enrichment_paused, probe_misses
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING run_id;

-- name: InsertSyncFailure :exec
INSERT INTO sync_failures (run_id, playlist_id, video_id, error, stage)
VALUES (?, ?, ?, ?, ?);

-- name: RecordVideoReadStarted :exec
-- Records that enrichment is about to send a read of the video.
INSERT INTO latest_video_read (latest_id, video_id, started_ts)
VALUES (1, sqlc.arg(video_id), sqlc.arg(started_ts))
ON CONFLICT (latest_id) DO UPDATE SET
    video_id = excluded.video_id,
    started_ts = excluded.started_ts;

-- name: LatestVideoReadStarted :one
-- When enrichment last began a read of a video, and empty when it never has.
SELECT CAST(coalesce(max(started_ts), '') AS TEXT) AS started_ts FROM latest_video_read;

-- name: LatestYtdlpPause :one
-- The pause of yt-dlp reads that ends last.
SELECT
    paused_ts,
    until_ts,
    cause,
    error
FROM ytdlp_pauses
ORDER BY until_ts DESC, pause_id DESC
LIMIT 1;

-- name: InsertYtdlpPause :exec
INSERT INTO ytdlp_pauses (paused_ts, until_ts, cause, error)
VALUES (?, ?, ?, ?);

-- name: InsertServiceCall :exec
INSERT INTO youtube_service_calls (client_id, method, sent_ts, quota_date, requests, units, error)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: SumServiceCallUnits :many
-- The units each service client's calls on quota_date cost.
SELECT
    client_id,
    CAST(sum(units) AS INTEGER) AS units
FROM youtube_service_calls
WHERE quota_date = ?
GROUP BY client_id
ORDER BY client_id;

-- name: SumRunsSince :one
-- The tracklist reads and the probe misses of the runs that finished after
-- since.
SELECT
    CAST(coalesce(sum(video_reads), 0) AS INTEGER) AS video_reads,
    CAST(coalesce(sum(probe_misses), 0) AS INTEGER) AS probe_misses
FROM sync_runs
WHERE finished_ts > sqlc.arg(since);

-- name: GetSyncRun :one
SELECT
    run_id,
    started_ts,
    finished_ts,
    quota_date,
    outcome,
    playlists,
    playlists_deleted,
    playlists_skipped,
    items_added,
    items_removed,
    requests,
    units,
    playlists_deferred,
    writes,
    write_units,
    video_reads,
    videos_enriched,
    tracks_found,
    videos_unreadable,
    is_rate_limited,
    is_enrichment_paused,
    probe_misses
FROM sync_runs
WHERE run_id = ?;

-- name: ListSyncFailures :many
SELECT
    sync_failure_id,
    run_id,
    playlist_id,
    error,
    video_id,
    stage
FROM sync_failures
WHERE run_id = ?
ORDER BY sync_failure_id;

-- name: CountQuotaSpentRuns :one
-- How many runs on quota_date ended on YouTube's quota refusal.
SELECT count(*) FROM sync_runs
WHERE quota_date = ? AND outcome = 'quota_spent';

-- name: ListPlaylistSummaries :many
-- Each playlist with how many items it holds, how many of those hold an
-- unavailable video, and how many hold a video enrichment has read, in no
-- order. Names sort by Unicode collation, and SQLite's NOCASE folds only ASCII.
SELECT
    p.playlist_id,
    p.title,
    p.description,
    p.privacy,
    CAST(count(pe.entry_id) AS INTEGER) AS item_count,
    CAST(coalesce(sum(v.is_unavailable), 0) AS INTEGER) AS unavailable_count,
    CAST(count(v.enriched_ts) AS INTEGER) AS enriched_count
FROM playlists AS p
LEFT JOIN playlist_entries AS pe ON p.playlist_id = pe.playlist_id
LEFT JOIN videos AS v ON pe.video_id = v.video_id
GROUP BY p.playlist_id;

-- name: GetPlaylistSummary :one
-- One playlist with the counts ListPlaylistSummaries gives each.
SELECT
    p.playlist_id,
    p.title,
    p.description,
    p.privacy,
    CAST(count(pe.entry_id) AS INTEGER) AS item_count,
    CAST(coalesce(sum(v.is_unavailable), 0) AS INTEGER) AS unavailable_count,
    CAST(count(v.enriched_ts) AS INTEGER) AS enriched_count
FROM playlists AS p
LEFT JOIN playlist_entries AS pe ON p.playlist_id = pe.playlist_id
LEFT JOIN videos AS v ON pe.video_id = v.video_id
WHERE p.playlist_id = ?
GROUP BY p.playlist_id;

-- name: ListPlaylistEntries :many
-- The server's order of a playlist, each entry with its video and the video's
-- track count.
SELECT
    pe.entry_id,
    pe.item_id,
    pe.position,
    v.video_id,
    v.title,
    v.channel_title,
    v.duration_seconds,
    v.upload_date,
    v.is_unavailable,
    v.enriched_ts,
    CAST((SELECT count(*) FROM tracks AS t WHERE t.video_id = v.video_id) AS INTEGER) AS track_count
FROM playlist_entries AS pe
INNER JOIN videos AS v ON pe.video_id = v.video_id
WHERE pe.playlist_id = ?
ORDER BY pe.position;

-- name: ListLibraryVideos :many
-- Every available video some playlist holds, narrowed by each filter that is
-- not NULL: the playlist holding it, and its shortest and longest duration. A
-- video whose duration is unknown satisfies neither bound.
SELECT
    v.video_id,
    v.title,
    v.channel_title,
    v.duration_seconds,
    v.upload_date,
    v.enriched_ts,
    CAST((SELECT count(*) FROM tracks AS t WHERE t.video_id = v.video_id) AS INTEGER) AS track_count
FROM videos AS v
WHERE
    v.is_unavailable = 0
    AND EXISTS (
        SELECT 1 FROM playlist_entries AS pe
        WHERE
            pe.video_id = v.video_id
            AND (CAST(sqlc.narg(playlist_id) AS TEXT) IS NULL OR pe.playlist_id = sqlc.narg(playlist_id))
    )
    AND (CAST(sqlc.narg(min_seconds) AS INTEGER) IS NULL OR v.duration_seconds >= sqlc.narg(min_seconds))
    AND (CAST(sqlc.narg(max_seconds) AS INTEGER) IS NULL OR v.duration_seconds <= sqlc.narg(max_seconds))
ORDER BY v.video_id;

-- name: ListVideoArtists :many
-- Every video's artists, with how many of its tracks name each, in no order.
-- One video's are ListArtistsOfVideo, a separate query because a filter that
-- may be NULL cannot be answered from the index.
SELECT
    video_id,
    artist,
    CAST(count(*) AS INTEGER) AS appearances
FROM tracks
WHERE artist IS NOT NULL AND artist != ''
GROUP BY video_id, artist;

-- name: ListArtistsOfVideo :many
-- The artists of the video video_id, as ListVideoArtists lists them.
SELECT
    video_id,
    artist,
    CAST(count(*) AS INTEGER) AS appearances
FROM tracks
WHERE
    video_id = ?
    AND artist IS NOT NULL AND artist != ''
GROUP BY video_id, artist;

-- name: ListArtistsOfVideos :many
-- The artists of the videos video_ids names, as ListVideoArtists lists them.
SELECT
    video_id,
    artist,
    CAST(count(*) AS INTEGER) AS appearances
FROM tracks
WHERE
    video_id IN (sqlc.slice(video_ids))
    AND artist IS NOT NULL AND artist != ''
GROUP BY video_id, artist;

-- name: ListVideoPlaylists :many
-- Every playlist holding each video, in no order.
SELECT DISTINCT
    pe.video_id,
    p.playlist_id,
    p.title
FROM playlist_entries AS pe
INNER JOIN playlists AS p ON pe.playlist_id = p.playlist_id;

-- name: ListPlaylistsOfVideo :many
-- Every playlist holding the video video_id, as ListVideoPlaylists lists them.
SELECT DISTINCT
    pe.video_id,
    p.playlist_id,
    p.title
FROM playlist_entries AS pe
INNER JOIN playlists AS p ON pe.playlist_id = p.playlist_id
WHERE pe.video_id = ?;

-- name: ListPlaylistsOfVideos :many
-- Every playlist holding each of the videos video_ids names, as
-- ListVideoPlaylists lists them.
SELECT DISTINCT
    pe.video_id,
    p.playlist_id,
    p.title
FROM playlist_entries AS pe
INNER JOIN playlists AS p ON pe.playlist_id = p.playlist_id
WHERE pe.video_id IN (sqlc.slice(video_ids));

-- name: InsertPlay :execrows
-- Records a play under the next handle, past every handle a deleted play
-- held, and records nothing when a play with that id is already stored.
INSERT INTO plays (play_id, handle, video_id, played_ts)
VALUES (
    sqlc.arg(play_id),
    (
        SELECT coalesce(max(taken.handle), 0) + 1
        FROM (
            SELECT p.handle FROM plays AS p
            UNION ALL
            SELECT d.handle FROM deleted_plays AS d
        ) AS taken
    ),
    sqlc.arg(video_id),
    sqlc.arg(played_ts)
)
ON CONFLICT (play_id) DO NOTHING;

-- name: IsPlayDeleted :one
-- Whether a deleted play had the id play_id, the handle handle, or an id
-- ending with the eight characters tail, each compared only when it is not
-- NULL.
SELECT EXISTS (
    SELECT 1 FROM deleted_plays AS d
    WHERE
        d.play_id = CAST(sqlc.narg(play_id) AS TEXT)
        OR d.handle = CAST(sqlc.narg(handle) AS INTEGER)
        OR substr(d.play_id, -8) = CAST(sqlc.narg(tail) AS TEXT)
) AS deleted;

-- name: KeepDeletedPlay :exec
-- Keeps a play's id and handle, before the play itself is deleted.
INSERT INTO deleted_plays (play_id, handle)
SELECT p.play_id, p.handle FROM plays AS p
WHERE p.play_id = ?;

-- name: DeletePlay :exec
-- Deletes a play.
DELETE FROM plays WHERE play_id = ?;

-- name: GetPlay :one
-- A play with its video.
SELECT
    pl.play_id,
    pl.handle,
    pl.played_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM plays AS pl
INNER JOIN videos AS v ON pl.video_id = v.video_id
WHERE pl.play_id = ?;

-- name: GetPlayByHandle :one
-- The play with the handle, with its video.
SELECT
    pl.play_id,
    pl.handle,
    pl.played_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM plays AS pl
INNER JOIN videos AS v ON pl.video_id = v.video_id
WHERE pl.handle = ?;

-- name: ListPlaysByTail :many
-- Every play whose id ends with the eight characters tail, with its video.
SELECT
    pl.play_id,
    pl.handle,
    pl.played_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM plays AS pl
INNER JOIN videos AS v ON pl.video_id = v.video_id
WHERE substr(pl.play_id, -8) = sqlc.arg(tail)
ORDER BY pl.handle;

-- name: ListNewestPlays :many
-- The newest plays, each with its video.
SELECT
    pl.play_id,
    pl.handle,
    pl.played_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM plays AS pl
INNER JOIN videos AS v ON pl.video_id = v.video_id
ORDER BY pl.played_ts DESC, pl.play_id DESC
LIMIT sqlc.arg(max_rows);

-- name: ListPlaysBefore :many
-- The plays that follow the play at played_ts with the id play_id in the order
-- newest first, each with its video. The row-value comparison is what lets
-- SQLite seek plays_by_time to the cursor rather than scan to it.
SELECT
    pl.play_id,
    pl.handle,
    pl.played_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM plays AS pl
INNER JOIN videos AS v ON pl.video_id = v.video_id
WHERE (pl.played_ts, pl.play_id) < (sqlc.arg(played_ts), sqlc.arg(play_id))
ORDER BY pl.played_ts DESC, pl.play_id DESC
LIMIT sqlc.arg(max_rows);

-- name: ListSuggestions :many
-- Available videos some playlist holds, or the named playlist when it is not
-- NULL, least recently played first and never played before any. Videos whose
-- last play is the same come in a random order.
SELECT
    v.video_id,
    v.title,
    v.channel_title,
    v.duration_seconds,
    CAST(count(pl.play_id) AS INTEGER) AS play_count,
    max(pl.played_ts) AS last_played_ts
FROM videos AS v
LEFT JOIN plays AS pl ON v.video_id = pl.video_id
WHERE
    v.is_unavailable = 0
    AND EXISTS (
        SELECT 1 FROM playlist_entries AS pe
        WHERE
            pe.video_id = v.video_id
            AND (CAST(sqlc.narg(playlist_id) AS TEXT) IS NULL OR pe.playlist_id = sqlc.narg(playlist_id))
    )
GROUP BY v.video_id
ORDER BY max(pl.played_ts) IS NOT NULL, max(pl.played_ts), random()
LIMIT sqlc.arg(max_rows);

-- name: ListNewestSyncRuns :many
-- The newest runs.
SELECT
    run_id,
    started_ts,
    finished_ts,
    quota_date,
    outcome,
    playlists,
    playlists_deleted,
    playlists_skipped,
    items_added,
    items_removed,
    requests,
    units,
    playlists_deferred,
    writes,
    write_units,
    video_reads,
    videos_enriched,
    tracks_found,
    videos_unreadable,
    is_rate_limited,
    is_enrichment_paused,
    probe_misses
FROM sync_runs
ORDER BY run_id DESC
LIMIT sqlc.arg(max_rows);

-- name: ListSyncRunsBefore :many
-- The runs before the run run_id, newest first.
SELECT
    run_id,
    started_ts,
    finished_ts,
    quota_date,
    outcome,
    playlists,
    playlists_deleted,
    playlists_skipped,
    items_added,
    items_removed,
    requests,
    units,
    playlists_deferred,
    writes,
    write_units,
    video_reads,
    videos_enriched,
    tracks_found,
    videos_unreadable,
    is_rate_limited,
    is_enrichment_paused,
    probe_misses
FROM sync_runs
WHERE run_id < sqlc.arg(run_id)
ORDER BY run_id DESC
LIMIT sqlc.arg(max_rows);

-- name: ListSyncFailuresBetween :many
-- The failures of every run from first_run_id to last_run_id, both included.
SELECT
    sync_failure_id,
    run_id,
    playlist_id,
    error,
    video_id,
    stage
FROM sync_failures
WHERE run_id BETWEEN sqlc.arg(first_run_id) AND sqlc.arg(last_run_id)
ORDER BY run_id, sync_failure_id;

-- name: GetLatestSyncRunWithOutcome :one
SELECT
    run_id,
    started_ts,
    finished_ts,
    quota_date,
    outcome,
    playlists,
    playlists_deleted,
    playlists_skipped,
    items_added,
    items_removed,
    requests,
    units,
    playlists_deferred,
    writes,
    write_units,
    video_reads,
    videos_enriched,
    tracks_found,
    videos_unreadable,
    is_rate_limited,
    is_enrichment_paused,
    probe_misses
FROM sync_runs
WHERE outcome = ?
ORDER BY run_id DESC
LIMIT 1;

-- name: CountLibrary :one
-- How many playlists, videos some playlist holds, of those videos how many are
-- unavailable, how many enrichment has read and how many hold a track, tracks
-- and plays the store holds.
SELECT
    CAST((SELECT count(*) FROM playlists) AS INTEGER) AS playlists,
    CAST((
        SELECT count(*) FROM videos AS v
        WHERE EXISTS (SELECT 1 FROM playlist_entries AS pe WHERE pe.video_id = v.video_id)
    ) AS INTEGER) AS videos,
    CAST((
        SELECT count(*) FROM videos AS v
        WHERE
            v.is_unavailable = 1
            AND EXISTS (SELECT 1 FROM playlist_entries AS pe WHERE pe.video_id = v.video_id)
    ) AS INTEGER) AS unavailable_videos,
    CAST((
        SELECT count(*) FROM videos AS v
        WHERE
            v.enriched_ts IS NOT NULL
            AND EXISTS (SELECT 1 FROM playlist_entries AS pe WHERE pe.video_id = v.video_id)
    ) AS INTEGER) AS enriched_videos,
    CAST((
        SELECT count(*) FROM videos AS v
        WHERE
            EXISTS (SELECT 1 FROM tracks AS t WHERE t.video_id = v.video_id)
            AND EXISTS (SELECT 1 FROM playlist_entries AS pe WHERE pe.video_id = v.video_id)
    ) AS INTEGER) AS videos_with_tracklist,
    CAST((SELECT count(*) FROM tracks) AS INTEGER) AS tracks,
    CAST((SELECT count(*) FROM plays) AS INTEGER) AS plays;

-- name: UpsertYouTubeWriteMethod :exec
INSERT INTO youtube_write_methods (method, label, description)
VALUES (?, ?, ?)
ON CONFLICT (method) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: UpsertYouTubeWriteOutcome :exec
INSERT INTO youtube_write_outcomes (outcome, label, description)
VALUES (?, ?, ?)
ON CONFLICT (outcome) DO UPDATE SET
    label = excluded.label,
    description = excluded.description;

-- name: InsertYouTubeWrite :one
-- Records a write as pending, before it is sent.
INSERT INTO youtube_writes (method, playlist_id, item_id, video_id, entry_id, position, sent_ts, quota_date, outcome)
VALUES (
    sqlc.arg(method),
    sqlc.narg(playlist_id),
    sqlc.narg(item_id),
    sqlc.narg(video_id),
    sqlc.narg(entry_id),
    sqlc.narg(position),
    sqlc.arg(sent_ts),
    sqlc.arg(quota_date),
    'pending'
)
RETURNING write_id;

-- name: SettleYouTubeWrite :execrows
-- Records how a pending write ended, and changes nothing for a write already
-- settled.
UPDATE youtube_writes SET
    playlist_id = sqlc.narg(playlist_id),
    item_id = coalesce(sqlc.narg(item_id), item_id),
    outcome = sqlc.arg(outcome),
    settled_ts = sqlc.arg(settled_ts),
    requests = sqlc.arg(requests),
    units = sqlc.arg(units),
    error = sqlc.narg(error)
WHERE write_id = sqlc.arg(write_id) AND outcome = 'pending';

-- name: GetYouTubeWrite :one
SELECT
    write_id,
    method,
    playlist_id,
    item_id,
    video_id,
    entry_id,
    position,
    sent_ts,
    quota_date,
    outcome,
    settled_ts,
    requests,
    units,
    error
FROM youtube_writes
WHERE write_id = ?;

-- name: CountItemWritesAfter :one
-- How many writes to the items of a playlist settled after after, or were sent
-- after it and have not settled.
SELECT count(*) FROM youtube_writes
WHERE
    playlist_id = sqlc.arg(playlist_id)
    AND method IN ('playlistItems.insert', 'playlistItems.update', 'playlistItems.delete')
    AND coalesce(settled_ts, sent_ts) > sqlc.arg(after);

-- name: SumWriteUnits :one
-- The units the writes sent on quota_date cost, and how many of them have not
-- settled, whose cost is not yet recorded.
SELECT
    CAST(coalesce(sum(units), 0) AS INTEGER) AS units,
    CAST(coalesce(sum(CASE WHEN outcome = 'pending' THEN 1 ELSE 0 END), 0) AS INTEGER) AS pending
FROM youtube_writes
WHERE quota_date = ?;

-- name: SumRunReadUnits :one
-- The units the sync runs on quota_date spent reading.
SELECT CAST(coalesce(sum(units - write_units), 0) AS INTEGER) FROM sync_runs
WHERE quota_date = ?;

-- name: LatestPlaylistWriteSettledAfter :one
-- The latest write creating, updating or deleting the playlist that settled
-- after settled_after with YouTube's answer that it made the write, or that the
-- playlist does not exist.
SELECT
    method,
    outcome
FROM youtube_writes
WHERE
    playlist_id = sqlc.arg(playlist_id)
    AND method IN ('playlists.insert', 'playlists.update', 'playlists.delete')
    AND outcome IN ('applied', 'absent')
    AND settled_ts > sqlc.arg(settled_after)
ORDER BY settled_ts DESC, write_id DESC
LIMIT 1;

-- name: InsertRating :execrows
-- Records a rating, and records nothing when one with that id is already
-- stored.
INSERT INTO ratings (rating_id, video_id, kind, message, position_seconds, is_position_estimated, rated_ts)
VALUES (
    sqlc.arg(rating_id), sqlc.arg(video_id), sqlc.arg(kind), sqlc.narg(message),
    sqlc.narg(position_seconds), sqlc.arg(is_position_estimated), sqlc.arg(rated_ts)
)
ON CONFLICT (rating_id) DO NOTHING;

-- name: InsertRatingTag :exec
INSERT INTO rating_tags (rating_id, tag)
VALUES (sqlc.arg(rating_id), sqlc.arg(tag))
ON CONFLICT DO NOTHING;

-- name: GetRating :one
-- A rating with its video.
SELECT
    r.rating_id,
    r.kind,
    r.message,
    r.position_seconds,
    r.is_position_estimated,
    r.rated_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM ratings AS r
INNER JOIN videos AS v ON r.video_id = v.video_id
WHERE r.rating_id = ?;

-- name: ListRatings :many
-- Ratings newest first, each with its video: of the video video_id only when
-- it is not NULL, and only those after the rating at before_ts with the id
-- before_id when those are not NULL.
SELECT
    r.rating_id,
    r.kind,
    r.message,
    r.position_seconds,
    r.is_position_estimated,
    r.rated_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM ratings AS r
INNER JOIN videos AS v ON r.video_id = v.video_id
WHERE
    (CAST(sqlc.narg(video_id) AS TEXT) IS NULL OR r.video_id = sqlc.narg(video_id))
    AND (
        CAST(sqlc.narg(before_ts) AS TEXT) IS NULL
        OR (r.rated_ts, r.rating_id) < (sqlc.narg(before_ts), sqlc.narg(before_id))
    )
ORDER BY r.rated_ts DESC, r.rating_id DESC
LIMIT sqlc.arg(max_rows);

-- name: ListRatingsOfVideo :many
-- Every rating of the video video_id newest first, each with its video.
SELECT
    r.rating_id,
    r.kind,
    r.message,
    r.position_seconds,
    r.is_position_estimated,
    r.rated_ts,
    v.video_id,
    v.title,
    v.channel_title
FROM ratings AS r
INNER JOIN videos AS v ON r.video_id = v.video_id
WHERE r.video_id = ?
ORDER BY r.rated_ts DESC, r.rating_id DESC;

-- name: ListRatingTags :many
-- The tags of every rating, in no order. One video's are ListRatingTagsOfVideo,
-- a separate query because a filter that may be NULL cannot be answered from
-- the index.
SELECT
    rt.rating_id,
    r.video_id,
    rt.tag
FROM rating_tags AS rt
INNER JOIN ratings AS r ON rt.rating_id = r.rating_id;

-- name: ListRatingTagsOfVideo :many
-- The tags of the ratings of the video video_id, in no order.
SELECT
    rt.rating_id,
    r.video_id,
    rt.tag
FROM rating_tags AS rt
INNER JOIN ratings AS r ON rt.rating_id = r.rating_id
WHERE r.video_id = ?;

-- name: ListTagsOfRatings :many
-- The tags of the ratings rating_ids names, in no order.
SELECT
    rt.rating_id,
    r.video_id,
    rt.tag
FROM rating_tags AS rt
INNER JOIN ratings AS r ON rt.rating_id = r.rating_id
WHERE rt.rating_id IN (sqlc.slice(rating_ids));

-- name: ListRatingIDsEndingWith :many
-- The ids of the ratings whose id ends with tail, a rating's whole id included.
SELECT rating_id FROM ratings
WHERE substr(rating_id, -length(sqlc.arg(tail))) = sqlc.arg(tail)
ORDER BY rating_id;

-- name: DeleteRating :exec
-- Deletes a rating, and its tags with it.
DELETE FROM ratings WHERE rating_id = ?;

-- name: ListVideoOpinions :many
-- Every rated video's likes, dislikes and notes counted, and the messages of
-- its ratings joined by newlines, oldest first. One video's are
-- ListOpinionsOfVideo, a separate query because a filter that may be NULL
-- cannot be answered from the index.
SELECT
    r.video_id,
    CAST(sum(r.kind = 'like') AS INTEGER) AS likes,
    CAST(sum(r.kind = 'dislike') AS INTEGER) AS dislikes,
    CAST(sum(r.kind = 'note') AS INTEGER) AS notes,
    CAST(coalesce(group_concat(r.message, char(10)), '') AS TEXT) AS messages
FROM (
    SELECT * FROM ratings
    ORDER BY rated_ts, rating_id
) AS r
GROUP BY r.video_id;

-- name: ListOpinionsOfVideo :many
-- The opinions of the video video_id, as ListVideoOpinions counts them: no row
-- when it holds no rating.
SELECT
    r.video_id,
    CAST(sum(r.kind = 'like') AS INTEGER) AS likes,
    CAST(sum(r.kind = 'dislike') AS INTEGER) AS dislikes,
    CAST(sum(r.kind = 'note') AS INTEGER) AS notes,
    CAST(coalesce(group_concat(r.message, char(10)), '') AS TEXT) AS messages
FROM (
    SELECT * FROM ratings
    WHERE video_id = ?
    ORDER BY rated_ts, rating_id
) AS r
GROUP BY r.video_id;

-- name: ListTagCounts :many
-- Every tag with how many videos carry it, most carried first.
SELECT
    rt.tag,
    CAST(count(DISTINCT r.video_id) AS INTEGER) AS videos
FROM rating_tags AS rt
INNER JOIN ratings AS r ON rt.rating_id = r.rating_id
GROUP BY rt.tag
ORDER BY videos DESC, rt.tag;

-- name: GetYouTubeSession :one
SELECT
    cookie_jar,
    stored_ts,
    last_ok_ts,
    last_refused_ts,
    last_error
FROM youtube_session
WHERE session_id = 1;

-- name: SetYouTubeSession :exec
-- Replaces the session with a new cookie jar, read signed in at stored_ts.
INSERT INTO youtube_session (session_id, cookie_jar, stored_ts, last_ok_ts, last_refused_ts, last_error)
VALUES (1, sqlc.arg(cookie_jar), sqlc.arg(stored_ts), sqlc.arg(stored_ts), NULL, NULL)
ON CONFLICT (session_id) DO UPDATE SET
    cookie_jar = excluded.cookie_jar,
    stored_ts = excluded.stored_ts,
    last_ok_ts = excluded.last_ok_ts,
    last_refused_ts = NULL,
    last_error = NULL;

-- name: RecordYouTubeSessionOK :exec
-- Keeps the jar yt-dlp wrote back after a read YouTube answered signed in.
UPDATE youtube_session SET
    cookie_jar = sqlc.arg(cookie_jar),
    last_ok_ts = sqlc.arg(read_ts)
WHERE session_id = 1;

-- name: RecordYouTubeSessionRefused :exec
UPDATE youtube_session SET
    last_refused_ts = sqlc.arg(read_ts),
    last_error = sqlc.arg(last_error)
WHERE session_id = 1;
