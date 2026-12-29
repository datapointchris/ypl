-- +goose Up

-- Every table the server keeps, as the store held them on SQLite. A load from
-- that store maps each table and column to the one here by name, so a name
-- changes only through a migration of its own. Each _ts column is a time in
-- UTC, and each quota_date the Pacific date YouTube counts a unit against.

-- Where a track's text came from. A lookup rather than a CHECK, so a new source
-- is an insert and has somewhere to keep its label.
CREATE TABLE track_sources (
    source TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

-- Keyed by YouTube's own video id, which is immutable and is the id every
-- request and response names. description, upload_date and enriched_ts are
-- NULL until enrichment has read the video, so a NULL description is "not read"
-- and '' is "read, and empty". upload_date is an ISO date.
CREATE TABLE videos (
    video_id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    channel_title TEXT NOT NULL,
    duration_seconds BIGINT,
    description TEXT,
    upload_date TEXT,
    is_unavailable BOOLEAN NOT NULL DEFAULT FALSE,
    enriched_ts TIMESTAMPTZ
);

-- One row per track inside a video: a mix's tracklist, or one row for a single
-- song. artist is NULL when the source text carried no separable artist, which
-- is a different fact from an empty name. A video's tracks are replaced
-- together, never reordered in place.
CREATE TABLE tracks (
    track_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    video_id TEXT NOT NULL REFERENCES videos (video_id) ON DELETE CASCADE,
    position BIGINT NOT NULL,
    start_seconds BIGINT,
    end_seconds BIGINT,
    artist TEXT,
    title TEXT NOT NULL,
    raw_text TEXT NOT NULL,
    source TEXT NOT NULL REFERENCES track_sources (source),
    UNIQUE (video_id, position)
);

-- Videos a full extraction did not store a tracklist for, with why and when to
-- read them again. Most are read again: a tracklist can be posted after the
-- video is, and a read can fail for a reason the next one does not meet. Kept
-- apart from videos.is_unavailable, which is what a playlist listing reports
-- and which every read rewrites.
--
-- attempts counts the reads of a video that stored no tracklist, and retry_ts
-- is when the video is read again. A NULL retry_ts stops the reading, which
-- takes either YouTube answering that no signed-out read will return the video
-- or enough attempts.
CREATE TABLE enrich_failures (
    video_id TEXT PRIMARY KEY REFERENCES videos (video_id) ON DELETE CASCADE,
    attempted_ts TIMESTAMPTZ NOT NULL,
    reason TEXT NOT NULL,
    attempts BIGINT NOT NULL DEFAULT 1 CHECK (attempts > 0),
    retry_ts TIMESTAMPTZ
);

-- Who can see a playlist, as YouTube names it.
CREATE TABLE playlist_privacies (
    privacy TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

-- How YouTube orders a playlist, the vocabulary playlists.sort draws from.
-- The row a new playlist takes is here, so the default holds before the
-- server first upserts the vocabulary whole.
CREATE TABLE playlist_sorts (
    sort TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

INSERT INTO playlist_sorts (sort, label, description) VALUES ('manual', 'Manual', '');

-- The YouTube methods a write calls, the vocabulary youtube_writes.method draws
-- from.
CREATE TABLE youtube_write_methods (
    method TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

-- How a write sent to YouTube ended, the vocabulary youtube_writes.outcome
-- draws from.
CREATE TABLE youtube_write_outcomes (
    outcome TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

-- Every write the server sends YouTube. A row is inserted pending before its
-- write is sent, and settled with YouTube's answer in the transaction that
-- stores what the answer changed, so a row left pending is a write whose answer
-- was never recorded. The server writes these about its own work, so they key
-- on the database's own integer.
--
-- playlist_id names no foreign key, since a write can delete its playlist, and
-- is NULL for a create YouTube has not answered with an id. settled_ts,
-- requests and units are when the write settled and what its attempts cost,
-- and error is why it did not apply.
--
-- item_id, video_id, entry_id and position are what an item write named: the
-- item it moved or deleted, or the item an insert made once YouTube answered,
-- the video an insert added and the entry it added it for, and the position a
-- write placed it at. entry_id names no foreign key, since an edit can remove
-- the entry while the write is sent.
CREATE TABLE youtube_writes (
    write_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    method TEXT NOT NULL REFERENCES youtube_write_methods (method),
    playlist_id TEXT,
    sent_ts TIMESTAMPTZ NOT NULL,
    quota_date TEXT NOT NULL,
    outcome TEXT NOT NULL REFERENCES youtube_write_outcomes (outcome),
    settled_ts TIMESTAMPTZ,
    requests BIGINT,
    units BIGINT,
    error TEXT,
    item_id TEXT,
    video_id TEXT,
    entry_id BIGINT,
    position BIGINT,
    CHECK (quota_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'),
    CHECK ((outcome = 'pending') = (settled_ts IS NULL)),
    CHECK ((outcome = 'pending') = (requests IS NULL)),
    CHECK ((outcome = 'pending') = (units IS NULL)),
    CHECK ((outcome IN ('pending', 'applied')) = (error IS NULL))
);

CREATE INDEX youtube_writes_by_playlist ON youtube_writes (playlist_id, settled_ts);

CREATE INDEX youtube_writes_by_quota_date ON youtube_writes (quota_date);

-- The playlists the channel owns, keyed by YouTube's own playlist id, with the
-- title, description and privacy YouTube last reported. revision counts the
-- changes to the order of the videos in the server's order of the playlist,
-- and sort is how YouTube orders it.
--
-- unanswered_write_id is the push write sent against the playlist's base whose
-- answer was never recorded, so YouTube may hold it too, until a read of the
-- playlist replaces the base. refused_write_id is the push write YouTube last
-- refused for a reason that says nothing about the video or the playlist's
-- sort, until the base or the server's order changes.
--
-- read_ts is when a sync last took up a read of the playlist's items, whatever
-- the read did, and read_item_count the count the channel's listing gave the
-- playlist before the last read that merged. The sweep takes the playlist whose
-- read_ts is oldest, so a read that keeps failing moves on like any other. A
-- probe lists every playlist for one unit and reads again only those whose
-- count moved from read_item_count, so the count is compared with YouTube's own
-- and never with the rows a read returned, which YouTube may count differently.
-- Both are NULL until the first read.
CREATE TABLE playlists (
    playlist_id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    description TEXT NOT NULL,
    privacy TEXT NOT NULL REFERENCES playlist_privacies (privacy),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    sort TEXT NOT NULL DEFAULT 'manual' REFERENCES playlist_sorts (sort),
    unanswered_write_id BIGINT REFERENCES youtube_writes (write_id),
    refused_write_id BIGINT REFERENCES youtube_writes (write_id),
    read_ts TIMESTAMPTZ,
    read_item_count BIGINT
);

-- The server's order of each playlist. An entry holds a video, and the id of
-- the YouTube playlist item holding it once YouTube has one; an entry with no
-- item id is one the push has yet to add. A playlist's rows are replaced
-- together, so a position is never renumbered in place and UNIQUE holds at
-- every statement. An entry id is never reused, since a push write names the
-- entry it adds a video for, and a new entry must not take the id of one an edit
-- removed while that write was in flight. An entry an edit keeps is inserted
-- again under its own id, which the identity issued before, so the identity
-- takes a value given it.
CREATE TABLE playlist_entries (
    entry_id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    playlist_id TEXT NOT NULL REFERENCES playlists (playlist_id) ON DELETE CASCADE,
    position BIGINT NOT NULL,
    video_id TEXT NOT NULL REFERENCES videos (video_id),
    item_id TEXT UNIQUE,
    UNIQUE (playlist_id, position)
);

-- The entries holding one video, which is how a video is shown with the
-- playlists it is in. Every other index on the table leads with the playlist.
CREATE INDEX playlist_entries_by_video ON playlist_entries (video_id);

-- What YouTube held of each playlist after the server last read it, with each
-- push write YouTube answered since, keyed by YouTube's playlistItem id.
-- is_placed is whether the item's position is where a push write put it, which
-- no read has shown.
CREATE TABLE base_items (
    item_id TEXT PRIMARY KEY,
    playlist_id TEXT NOT NULL REFERENCES playlists (playlist_id) ON DELETE CASCADE,
    position BIGINT NOT NULL,
    video_id TEXT NOT NULL REFERENCES videos (video_id),
    is_placed BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE (playlist_id, position)
);

-- How a sync run ended.
CREATE TABLE sync_outcomes (
    outcome TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    description TEXT NOT NULL
);

-- Which half of a run a failure is from, the vocabulary sync_failures.stage
-- draws on.
CREATE TABLE sync_stages (
    stage TEXT PRIMARY KEY,
    description TEXT NOT NULL
);

INSERT INTO sync_stages (stage, description) VALUES
('sync', 'Reading the channel''s playlists and writing back what an edit changed'),
('enrichment', 'Reading tracklists for the videos those playlists hold');

-- One row per sync run, written when it ends. The server writes these about its
-- own work, so they key on the database's own integer. quota_date is the
-- Pacific date the run started on, which its units count against, and requests
-- and units are what the run's own requests cost.
--
-- playlists_deferred is how many playlists a run left for the next because a
-- write to their items was newer than its read of them, writes how many writes
-- it pushed, and write_units the units of those among its own.
--
-- video_reads, videos_enriched, tracks_found and videos_unreadable are what a
-- run's enrichment did: how many videos it read with yt-dlp, how many of those
-- it stored a tracklist for and how many tracks those held, and how many it
-- found closed to reading for good. is_rate_limited marks the run whose own
-- read YouTube refused, which a pause is counted from. is_enrichment_paused is
-- whether the run made no read because YouTube refused one within the pause
-- enrichment keeps after a refusal. A run that recorded the pause as a failure
-- would be partial for every run of the day after one refusal.
--
-- probe_misses is how many playlists a pass read on its sweep and found changed
-- on YouTube although the probe had not flagged them: an addition or removal
-- the listing's count did not show.
CREATE TABLE sync_runs (
    run_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    started_ts TIMESTAMPTZ NOT NULL,
    finished_ts TIMESTAMPTZ NOT NULL,
    quota_date TEXT NOT NULL,
    outcome TEXT NOT NULL REFERENCES sync_outcomes (outcome),
    playlists BIGINT NOT NULL,
    playlists_deleted BIGINT NOT NULL,
    playlists_skipped BIGINT NOT NULL,
    items_added BIGINT NOT NULL,
    items_removed BIGINT NOT NULL,
    requests BIGINT NOT NULL,
    units BIGINT NOT NULL,
    playlists_deferred BIGINT NOT NULL DEFAULT 0,
    writes BIGINT NOT NULL DEFAULT 0,
    write_units BIGINT NOT NULL DEFAULT 0,
    video_reads BIGINT NOT NULL DEFAULT 0,
    videos_enriched BIGINT NOT NULL DEFAULT 0,
    tracks_found BIGINT NOT NULL DEFAULT 0,
    videos_unreadable BIGINT NOT NULL DEFAULT 0,
    is_rate_limited BOOLEAN NOT NULL DEFAULT FALSE,
    is_enrichment_paused BOOLEAN NOT NULL DEFAULT FALSE,
    probe_misses BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX sync_runs_by_quota_date ON sync_runs (quota_date);

-- What went wrong in a run. playlist_id is NULL for a failure of the whole run,
-- and names no foreign key, since the playlist may be deleted afterwards.
-- video_id is the video a failure is about, when it is one video's, and names
-- no foreign key for the same reason. A failure of the sync as a whole and a
-- failure of its enrichment as a whole both name no playlist and no video, so
-- stage is what tells them apart.
CREATE TABLE sync_failures (
    sync_failure_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id BIGINT NOT NULL REFERENCES sync_runs (run_id) ON DELETE CASCADE,
    playlist_id TEXT,
    error TEXT NOT NULL,
    video_id TEXT,
    stage TEXT NOT NULL DEFAULT 'sync' REFERENCES sync_stages (stage)
);

-- One row per listen. A play is a user's log entry, keyed by a UUIDv7 the
-- client generates, so a client that sends the same play twice records it once.
-- handle is the short number the server assigns, for a person to type where the
-- UUID would otherwise be the only way to name the play.
CREATE TABLE plays (
    play_id TEXT PRIMARY KEY,
    handle BIGINT NOT NULL UNIQUE CHECK (handle > 0),
    video_id TEXT NOT NULL REFERENCES videos (video_id),
    played_ts TIMESTAMPTZ NOT NULL
);

CREATE INDEX plays_by_video ON plays (video_id, played_ts);

-- Plays newest first, the order they are listed and paged in.
CREATE INDEX plays_by_time ON plays (played_ts, play_id);

-- A deleted play keeps its id and its handle here, so neither names another
-- play later. A handle is what a person types, and one given out again would
-- make an old command reach a different listen. An id sent again after its
-- play was deleted is refused rather than stored a second time.
--
-- handle is not unique. A server older than the table numbered handles from
-- plays alone, so it could give a deleted play's handle to a new play, and
-- deleting that play later records the handle a second time. Nothing reads the
-- column but the next handle's max() and the lookup of a deleted play, and a
-- second row changes neither answer.
CREATE TABLE deleted_plays (
    play_id TEXT PRIMARY KEY,
    handle BIGINT NOT NULL CHECK (handle > 0)
);

-- One row per like, dislike or note a person left on a mix, as many as they
-- like. Rows are appended and never edited, and nothing is derived from them
-- but counts: the listing is the record. A like or a dislike may carry a
-- message, and a note always does. rating_id is a UUIDv7 the client generates,
-- so an entry sent twice is stored once.
--
-- position_seconds is where in the mix the rating was left, in seconds from its
-- start, and NULL where nobody said. is_position_estimated is true when the
-- position came from YouTube's resume point for the video, which is a whole
-- percentage of its length and so approximate, and false when a person typed
-- it.
CREATE TABLE ratings (
    rating_id TEXT PRIMARY KEY,
    video_id TEXT NOT NULL REFERENCES videos (video_id),
    kind TEXT NOT NULL CHECK (kind IN ('like', 'dislike', 'note')),
    message TEXT CHECK (message IS NULL OR length(message) > 0),
    rated_ts TIMESTAMPTZ NOT NULL,
    position_seconds BIGINT CHECK (position_seconds IS NULL OR position_seconds >= 0),
    is_position_estimated BOOLEAN NOT NULL DEFAULT FALSE,
    CHECK (kind != 'note' OR message IS NOT NULL)
);

CREATE INDEX ratings_by_video ON ratings (video_id, rated_ts);

-- Ratings newest first, the order they are listed and paged in.
CREATE INDEX ratings_by_time ON ratings (rated_ts, rating_id);

-- Free-form tags a rating carried, in the canonical form the server stores.
CREATE TABLE rating_tags (
    rating_id TEXT NOT NULL REFERENCES ratings (rating_id) ON DELETE CASCADE,
    tag TEXT NOT NULL CHECK (length(tag) > 0),
    PRIMARY KEY (rating_id, tag)
);

CREATE INDEX rating_tags_by_tag ON rating_tags (tag);

-- The signed-in YouTube session the watch history is read with, as a Netscape
-- cookie jar sealed by api/jarseal under a key the store never holds. One row
-- at most. yt-dlp writes the jar back after each read with the cookies YouTube
-- rotated, and the server stores that version, so the session lasts as long as
-- nobody opens it in a browser.
--
-- last_ok_ts and last_refused_ts are the latest read YouTube answered signed
-- in and the latest it answered signed out; last_error is the refusal's line.
CREATE TABLE youtube_session (
    session_id BIGINT PRIMARY KEY CHECK (session_id = 1),
    cookie_jar TEXT NOT NULL,
    stored_ts TIMESTAMPTZ NOT NULL,
    last_ok_ts TIMESTAMPTZ,
    last_refused_ts TIMESTAMPTZ,
    last_error TEXT
);

-- When enrichment last began a read of a video through yt-dlp, and which video.
-- One row, written before the read is sent, so a read a restart cut short still
-- counts. The reading that starts after a restart waits out its pace from here.
CREATE TABLE latest_video_read (
    latest_id BIGINT PRIMARY KEY CHECK (latest_id = 1),
    video_id TEXT NOT NULL,
    started_ts TIMESTAMPTZ NOT NULL
);

-- Every pause of the server's reads of YouTube through yt-dlp: when it began,
-- when it ends, why, and the failure of the read that began it. The server
-- takes up the latest one as it starts, so a restart does not read into a
-- refusal that still holds.
CREATE TABLE ytdlp_pauses (
    pause_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    paused_ts TIMESTAMPTZ NOT NULL,
    until_ts TIMESTAMPTZ NOT NULL,
    cause TEXT NOT NULL CHECK (cause IN ('refused', 'failing')),
    error TEXT NOT NULL
);

-- Every request a service client's call sent to the Data API: the client, the
-- method, when it was sent and the Pacific date whose quota it counts against,
-- what its attempts cost, and why it failed where it did. The day's quota is
-- this beside youtube_writes and the sync runs' reads.
CREATE TABLE youtube_service_calls (
    call_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    client_id TEXT NOT NULL,
    method TEXT NOT NULL,
    sent_ts TIMESTAMPTZ NOT NULL,
    quota_date TEXT NOT NULL,
    requests BIGINT NOT NULL,
    units BIGINT NOT NULL,
    error TEXT,
    CHECK (quota_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'),
    CHECK (requests >= 0 AND units >= 0)
);

CREATE INDEX youtube_service_calls_by_date ON youtube_service_calls (quota_date, client_id);

-- +goose Down

DROP TABLE youtube_service_calls;
DROP TABLE ytdlp_pauses;
DROP TABLE latest_video_read;
DROP TABLE youtube_session;
DROP TABLE rating_tags;
DROP TABLE ratings;
DROP TABLE deleted_plays;
DROP TABLE plays;
DROP TABLE sync_failures;
DROP TABLE sync_runs;
DROP TABLE sync_stages;
DROP TABLE sync_outcomes;
DROP TABLE base_items;
DROP TABLE playlist_entries;
DROP TABLE playlists;
DROP TABLE youtube_writes;
DROP TABLE youtube_write_outcomes;
DROP TABLE youtube_write_methods;
DROP TABLE playlist_sorts;
DROP TABLE playlist_privacies;
DROP TABLE enrich_failures;
DROP TABLE tracks;
DROP TABLE videos;
DROP TABLE track_sources;
