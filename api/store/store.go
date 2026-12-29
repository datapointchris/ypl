// Package store is the API's SQLite database: its schema migrations, the lookup
// rows every open seeds, and the typed queries sqlc generates from queries.sql.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/datapointchris/ypl/api/merge"
	"github.com/datapointchris/ypl/api/store/generated"
	"github.com/datapointchris/ypl/api/tracklist"
	"github.com/datapointchris/ypl/api/youtube"
)

//go:embed migrations/*.sql
var migrations embed.FS

// described is the label and the description that a lookup row gives one
// member of its vocabulary.
type described struct {
	Label       string
	Description string
}

// description is what about says of member, a member that another package
// declares. The error names a member that about leaves out, because its
// lookup table would then lack the row that the member's references need.
func description[M ~string](about map[M]described, member M) (described, error) {
	said, ok := about[member]
	if !ok {
		return described{}, fmt.Errorf("the store describes no %q", member)
	}
	return said, nil
}

// trackSources describes each place a read finds a tracklist, the vocabulary
// tracks.source draws from. tracklist.Sources says which places there are, and
// every open upserts a row for each. The upsert never deletes, so a source a
// store already holds stays with its tracks.
var trackSources = map[tracklist.Source]described{
	tracklist.SourceChapter:     {Label: "Chapter", Description: "A chapter of the video, whose start and end are numbers rather than text anything parsed. yt-dlp reports a chapter YouTube marked and one it derived from the description alike"},
	tracklist.SourceDescription: {Label: "Description", Description: "Parsed from the video description"},
	tracklist.SourceComment:     {Label: "Comment", Description: "Parsed from timestamped lines in one of the video's top comments"},
}

// How a sync run ended, the vocabulary sync_runs.outcome draws from.
const (
	OutcomeOK         = "ok"
	OutcomePartial    = "partial"
	OutcomeQuotaSpent = "quota_spent"
	OutcomeFailed     = "failed"
	OutcomeCanceled   = "canceled"
)

// Which half of a run a failure happened in, the vocabulary
// sync_failures.stage draws from.
const (
	StageSync       = "sync"
	StageEnrichment = "enrichment"
)

// syncStages is the sync_stages vocabulary, upserted on every open.
var syncStages = []generated.UpsertSyncStageParams{
	{Stage: StageSync, Description: "Reading the channel's playlists and writing back what an edit changed"},
	{Stage: StageEnrichment, Description: "Reading tracklists for the videos those playlists hold"},
}

// syncOutcomes is the sync_outcomes vocabulary, upserted on every open.
var syncOutcomes = []generated.UpsertSyncOutcomeParams{
	{Outcome: OutcomeOK, Label: "Synced", Description: "Every listed playlist was merged, or left for the next run because its items were written within the read lag, no push write was refused, unanswered or held back, and no read of a video failed. Reads of videos paused after YouTube refused one end this way too, which is recorded on the run rather than as a failure of it"},
	{Outcome: OutcomePartial, Label: "Partly synced", Description: "The run finished, and a playlist was skipped, a push write was refused, unanswered or held back, the day's quota had no room for a write beside the reads of the day's remaining runs, the interval's runs read more than a day's quota, or a read of a video failed"},
	{Outcome: OutcomeQuotaSpent, Label: "Quota spent", Description: "YouTube refused a request for the day's quota, in this run or an earlier one on the same Pacific date"},
	{Outcome: OutcomeFailed, Label: "Failed", Description: "An error ended the run before it finished"},
	{Outcome: OutcomeCanceled, Label: "Canceled", Description: "The run was canceled before it finished"},
}

// How a write sent to YouTube ended, the vocabulary youtube_writes.outcome draws
// from.
const (
	WritePending    = "pending"
	WriteApplied    = "applied"
	WriteAbsent     = "absent"
	WriteRefused    = "refused"
	WriteQuotaSpent = "quota_spent"
	WriteUnanswered = "unanswered"
)

// youtubeWriteOutcomes is the youtube_write_outcomes vocabulary, upserted on
// every open.
var youtubeWriteOutcomes = []generated.UpsertYouTubeWriteOutcomeParams{
	{Outcome: WritePending, Label: "Pending", Description: "Recorded before the write was sent, with no answer recorded: the write is in flight, or the server stopped before recording its answer"},
	{Outcome: WriteApplied, Label: "Applied", Description: "YouTube answered that it made the write"},
	{Outcome: WriteAbsent, Label: "Target absent", Description: "YouTube answered that the playlist or item the write named does not exist"},
	{Outcome: WriteRefused, Label: "Refused", Description: "YouTube refused the write and did not make it"},
	{Outcome: WriteQuotaSpent, Label: "Quota spent", Description: "YouTube refused the write because the day's quota is spent"},
	{Outcome: WriteUnanswered, Label: "Unanswered", Description: "No answer arrived, or none that says what YouTube did, so YouTube may or may not have made the write"},
}

// youtubeWriteMethods is the youtube_write_methods vocabulary, upserted on every
// open. It holds each write the youtube package makes.
var youtubeWriteMethods = []generated.UpsertYouTubeWriteMethodParams{
	{Method: youtube.MethodPlaylistsInsert, Label: "Create a playlist", Description: "Creates a private playlist with a title and a description"},
	{Method: youtube.MethodPlaylistsUpdate, Label: "Change a playlist's details", Description: "Sets a playlist's title and description together"},
	{Method: youtube.MethodPlaylistsDelete, Label: "Delete a playlist", Description: "Deletes a playlist and every item in it"},
	{Method: youtube.MethodPlaylistItemsInsert, Label: "Add a video", Description: "Adds a video to a playlist, at a position or at its end"},
	{Method: youtube.MethodPlaylistItemsUpdate, Label: "Move an item", Description: "Moves an item to a position in its playlist"},
	{Method: youtube.MethodPlaylistItemsDelete, Label: "Remove an item", Description: "Removes an item from its playlist"},
}

// playlistPrivacies describes each privacy YouTube reports for a playlist, the
// playlist_privacies vocabulary. youtube.Privacies says which privacies there
// are, and every open upserts a row for each.
var playlistPrivacies = map[string]described{
	"public":   {Label: "Public", Description: "Anyone can find and watch the playlist"},
	"unlisted": {Label: "Unlisted", Description: "Anyone with the link can watch the playlist"},
	"private":  {Label: "Private", Description: "Only the channel can see the playlist"},
}

// How YouTube orders a playlist, the vocabulary playlists.sort draws from, as
// the playlists table holds it.
const (
	SortManual    = string(merge.Manual)
	SortAutomatic = string(merge.Automatic)
)

// playlistSorts describes each way YouTube orders a playlist, the
// playlist_sorts vocabulary. merge.Sorts says which sorts there are, and every
// open upserts a row for each.
var playlistSorts = map[merge.Sort]described{
	merge.Manual:    {Label: "Manual", Description: "YouTube keeps the order writes put the playlist in, so the push writes positions"},
	merge.Automatic: {Label: "Automatic", Description: "YouTube refused a write naming a position, so a merge takes YouTube's order and the push adds a video at the end, until an edit of the order tries positions again"},
}

// WriteOutcomes is every member of the youtube_write_outcomes vocabulary.
func WriteOutcomes() []string {
	outcomes := make([]string, len(youtubeWriteOutcomes))
	for i, outcome := range youtubeWriteOutcomes {
		outcomes[i] = outcome.Outcome
	}
	return outcomes
}

// Entry is one entry of the server's order of a playlist: its id, the video in
// it, and the id of the YouTube item holding the video, which is empty until
// YouTube has one. An entry whose ID is 0 is new, and takes an id as it is
// stored.
type Entry struct {
	ID      int64
	VideoID string
	ItemID  string
}

// BaseItem is one item of a playlist's base: its playlistItem id, the video in
// it, and whether its position is where a push write put it, which no read has
// shown.
type BaseItem struct {
	ItemID  string
	VideoID string
	Placed  bool
}

// Store is a database with its migrations applied and its lookups seeded.
//
// Writes go through one connection, so two writers never race on
// busy_timeout and fail with SQLITE_BUSY under load. Reads go through a pool
// of their own, so a read never waits behind a write transaction, and each of
// its connections opens refusing writes.
type Store struct {
	writer *sql.DB
	reader *sql.DB

	// Queries runs on the single writer connection, one statement at a time.
	// Writes that have to land together go through InTx. It waits behind any
	// transaction under way, so a plain read goes through Reads.
	Queries *generated.Queries

	// Reads runs on the read pool, one statement at a time, and fails any write
	// with SQLITE_READONLY. Reads that have to see one state go through
	// InReadTx.
	Reads *generated.Queries
}

// Tx is one transaction's queries, with the writes that are only correct
// inside a transaction.
type Tx struct {
	*generated.Queries
}

// Path is YPL_DATABASE_PATH, or api.db in ypl's directory under $XDG_DATA_HOME.
// The database is data rather than state: the server keeps the only copy of
// what it stores.
func Path() (string, error) {
	path := os.Getenv("YPL_DATABASE_PATH")
	if retired := os.Getenv("DATABASE_PATH"); retired != "" && retired != path {
		return "", errors.New("DATABASE_PATH is retired: set YPL_DATABASE_PATH instead")
	}
	if path != "" {
		return path, nil
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find the data directory: %w", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "ypl", "api.db"), nil
}

// URI is the file: URI naming path, with query as its parameters. It carries no
// host, so a relative path stays a path: `file://api.db` would make SQLite read
// api.db as the URI's authority.
func URI(path, query string) string {
	return (&url.URL{Scheme: "file", Path: path, OmitHost: true, RawQuery: query}).String()
}

// Open opens the database at path, creating it and its directory if needed,
// then applies every pending migration and seeds the lookup tables.
func Open(ctx context.Context, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create the database directory: %w", err)
	}
	// Pragmas go in the URI because a pragma set with a statement configures
	// only the pooled connection that ran it. The driver applies these to every
	// connection as it opens.
	//
	// _txlock=immediate makes a write transaction take the write lock as it
	// begins. One that reads before it writes otherwise holds a snapshot that a
	// commit on another connection makes stale, and its first write then fails
	// with SQLITE_BUSY without busy_timeout waiting.
	writer, err := sql.Open("sqlite", URI(path, "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	writer.SetMaxOpenConns(1)
	unlock, err := lockMigrations(path)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	err = migrate(ctx, writer)
	unlock()
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	// The read pool opens once the writer has made the file and set WAL, which
	// the file keeps. query_only refuses every write on each of its
	// connections. A read transaction begins deferred, so it takes no
	// _txlock.
	reader, err := sql.Open("sqlite", URI(path, "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=query_only(1)"))
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open %s for reading: %w", path, err)
	}
	st := &Store{writer: writer, reader: reader, Queries: generated.New(writer), Reads: generated.New(reader)}
	if err := st.seed(ctx); err != nil {
		_ = st.Close()
		return nil, err
	}
	if err := st.Rederive(ctx); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

// Rederive sets each stored track's artist and title to what this release's
// parser makes of the text the track was read from, with each tracklist
// written title first read the right way round, as tracklist.Orient judges
// it. raw_text keeps that text whole, so a parser that learns a shape of line
// corrects every track read before it, and no migration restates the parser's
// rules in SQL. A text the parser makes no track of keeps what it holds.
//
// Open runs it, and so does enrichment once it stores a tracklist, since each
// tracklist is judged against all the others.
func (s *Store) Rederive(ctx context.Context) error {
	return s.InTx(ctx, func(tx *Tx) error {
		rows, err := tx.ListTrackTexts(ctx)
		if err != nil {
			return fmt.Errorf("read the stored tracks: %w", err)
		}
		lists := map[string][]tracklist.Track{}
		for _, row := range rows {
			artist, title, ok := tracklist.Rederive(row.RawText, tracklist.Source(row.Source))
			if !ok {
				artist, title = row.Artist.String, row.Title
			}
			lists[row.VideoID] = append(lists[row.VideoID], tracklist.Track{Artist: artist, Title: title})
		}
		tracklist.Orient(lists)
		next := map[string]int{}
		for _, row := range rows {
			track := lists[row.VideoID][next[row.VideoID]]
			next[row.VideoID]++
			derived := sql.NullString{String: track.Artist, Valid: track.Artist != ""}
			if derived == row.Artist && track.Title == row.Title {
				continue
			}
			if err := tx.SetTrackArtistAndTitle(ctx, generated.SetTrackArtistAndTitleParams{
				Artist: derived, Title: track.Title, TrackID: row.TrackID,
			}); err != nil {
				return fmt.Errorf("derive track %d again: %w", row.TrackID, err)
			}
		}
		return nil
	})
}

// Close closes the writer and the read pool.
func (s *Store) Close() error {
	return errors.Join(s.writer.Close(), s.reader.Close())
}

// InTx runs fn inside one transaction on the writer, committing when fn
// returns nil and rolling back otherwise. The transaction holds the only write
// connection, so fn writes through tx and never through Queries.
func (s *Store) InTx(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(&Tx{Queries: s.Queries.WithTx(tx)}); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// InReadTx runs fn inside one read transaction and rolls it back when fn
// returns. Every statement fn runs reads the database as it stood at fn's first
// read, whatever commits on another connection meanwhile, and a write fn makes
// fails with SQLITE_READONLY.
//
// The driver does not enforce a read-only transaction, so the refusal comes
// from the read pool, whose every connection opens query_only.
func (s *Store) InReadTx(ctx context.Context, fn func(*generated.Queries) error) error {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin read transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(s.Reads.WithTx(tx))
}

// ReplaceTracks sets a video's tracklist to tracks, removing every track it
// held before. Each track's VideoID is set from videoID.
func (tx *Tx) ReplaceTracks(ctx context.Context, videoID string, tracks []generated.InsertTrackParams) error {
	if err := tx.DeleteTracks(ctx, videoID); err != nil {
		return fmt.Errorf("delete tracks of %s: %w", videoID, err)
	}
	for _, track := range tracks {
		track.VideoID = videoID
		if err := tx.InsertTrack(ctx, track); err != nil {
			return fmt.Errorf("insert track %d of %s from source %q: %w", track.Position, videoID, track.Source, err)
		}
	}
	return nil
}

// Entries is the server's order of the playlist playlistID.
func Entries(ctx context.Context, q *generated.Queries, playlistID string) ([]Entry, error) {
	rows, err := q.ListEntries(ctx, playlistID)
	if err != nil {
		return nil, fmt.Errorf("read the entries of %s: %w", playlistID, err)
	}
	entries := make([]Entry, len(rows))
	for i, row := range rows {
		entries[i] = Entry{ID: row.EntryID, VideoID: row.VideoID, ItemID: row.ItemID.String}
	}
	return entries, nil
}

// Base is what YouTube held of the playlist playlistID after the server last
// read it, with each push write YouTube answered since.
func Base(ctx context.Context, q *generated.Queries, playlistID string) ([]BaseItem, error) {
	rows, err := q.ListBaseItems(ctx, playlistID)
	if err != nil {
		return nil, fmt.Errorf("read the base of %s: %w", playlistID, err)
	}
	items := make([]BaseItem, len(rows))
	for i, row := range rows {
		items[i] = BaseItem{ItemID: row.ItemID, VideoID: row.VideoID, Placed: row.IsPlaced}
	}
	return items, nil
}

// ErrRevisionMoved is the refusal of a change to a playlist's order made at a
// revision the order has moved past.
var ErrRevisionMoved = errors.New("the playlist's order is no longer at the revision the change was made at")

// ReplaceOrder sets the server's order of the playlist playlistID to entries, if
// the order is at revision, and returns the revision it leaves. An entry keeps
// its id, and a new one takes the next.
//
// The revision counts each change to the order of the videos, which is what a
// client edits, and not an entry taking the YouTube item a push made. A change
// releases the push write YouTube refused, since the push plans again from it.
func (tx *Tx) ReplaceOrder(ctx context.Context, playlistID string, revision int64, entries []Entry) (int64, error) {
	state, err := tx.GetPlaylistState(ctx, playlistID)
	switch {
	case err != nil:
		return 0, fmt.Errorf("read the state of %s: %w", playlistID, err)
	case state.Revision != revision:
		return 0, fmt.Errorf("%w: %s is at %d, not %d", ErrRevisionMoved, playlistID, state.Revision, revision)
	}
	stored, err := Entries(ctx, tx.Queries, playlistID)
	if err != nil {
		return 0, err
	}
	if slices.Equal(stored, entries) {
		return revision, nil
	}
	if err := tx.DeleteEntries(ctx, playlistID); err != nil {
		return 0, fmt.Errorf("delete the entries of %s: %w", playlistID, err)
	}
	for position, entry := range entries {
		row := generated.InsertEntryParams{
			EntryID:    sql.NullInt64{Int64: entry.ID, Valid: entry.ID != 0},
			PlaylistID: playlistID,
			Position:   int64(position),
			VideoID:    entry.VideoID,
			ItemID:     sql.NullString{String: entry.ItemID, Valid: entry.ItemID != ""},
		}
		if err := tx.InsertEntry(ctx, row); err != nil {
			return 0, fmt.Errorf("insert entry %d of video %s at %d in %s: %w", entry.ID, entry.VideoID, position, playlistID, err)
		}
	}
	if err := tx.SetRefusedWrite(ctx, generated.SetRefusedWriteParams{PlaylistID: playlistID}); err != nil {
		return 0, fmt.Errorf("release the refused write of %s: %w", playlistID, err)
	}
	sameVideo := func(a, b Entry) bool { return a.VideoID == b.VideoID }
	if slices.EqualFunc(stored, entries, sameVideo) {
		return revision, nil
	}
	bumped, err := tx.BumpRevision(ctx, generated.BumpRevisionParams{PlaylistID: playlistID, Revision: revision})
	switch {
	case err != nil:
		return 0, fmt.Errorf("count the change to the order of %s: %w", playlistID, err)
	case bumped != 1:
		return 0, fmt.Errorf("%w: %s moved past %d", ErrRevisionMoved, playlistID, revision)
	}
	return revision + 1, nil
}

// ReplaceBase sets the base of the playlist playlistID to items, in order. A
// change to the items or their order releases the push write YouTube refused,
// since the push plans again from it.
//
// It rewrites only the span between the rows that items shares with the stored
// base at its start and at its end. The rows after that span move by one
// statement pair, so a push write's insert or delete costs about one row, and
// not the whole playlist.
func (tx *Tx) ReplaceBase(ctx context.Context, playlistID string, items []BaseItem) error {
	stored, err := Base(ctx, tx.Queries, playlistID)
	if err != nil {
		return err
	}
	if slices.Equal(stored, items) {
		return nil
	}
	if err := tx.rewriteBaseSpan(ctx, playlistID, stored, items); err != nil {
		return err
	}
	sameItem := func(a, b BaseItem) bool { return a.ItemID == b.ItemID && a.VideoID == b.VideoID }
	if slices.EqualFunc(stored, items, sameItem) {
		return nil
	}
	if err := tx.SetRefusedWrite(ctx, generated.SetRefusedWriteParams{PlaylistID: playlistID}); err != nil {
		return fmt.Errorf("release the refused write of %s: %w", playlistID, err)
	}
	return nil
}

// rewriteBaseSpan turns the stored base of playlistID into items. The rows the
// two share at the start stay where they are. The rows they share at the end
// keep their place in the list and move by the change in its length. Only the
// rows between are deleted and inserted.
//
// The order of the steps keeps every statement clear of UNIQUE (playlist_id,
// position) and of the item_id key. The span's rows are deleted first. The
// shared end is then parked at negative positions and placed at its shifted
// ones, which the span's new rows do not reach. An inserted item can match no
// row left in place, because items holds each item once.
func (tx *Tx) rewriteBaseSpan(ctx context.Context, playlistID string, stored, items []BaseItem) error {
	shorter := min(len(stored), len(items))
	start := 0
	for start < shorter && stored[start] == items[start] {
		start++
	}
	shared := 0
	for start+shared < shorter && stored[len(stored)-1-shared] == items[len(items)-1-shared] {
		shared++
	}
	storedEnd, itemsEnd := len(stored)-shared, len(items)-shared

	if start < storedEnd {
		span := generated.DeleteBaseSpanParams{PlaylistID: playlistID, FromPosition: int64(start), ToPosition: int64(storedEnd)}
		if err := tx.DeleteBaseSpan(ctx, span); err != nil {
			return fmt.Errorf("delete the base items at %d to %d in %s: %w", start, storedEnd, playlistID, err)
		}
	}
	if shift := itemsEnd - storedEnd; shift != 0 && shared > 0 {
		if err := tx.ParkBaseTail(ctx, generated.ParkBaseTailParams{PlaylistID: playlistID, FromPosition: int64(storedEnd)}); err != nil {
			return fmt.Errorf("park the base items from %d in %s: %w", storedEnd, playlistID, err)
		}
		if err := tx.PlaceParkedBaseTail(ctx, generated.PlaceParkedBaseTailParams{Shift: int64(shift), PlaylistID: playlistID}); err != nil {
			return fmt.Errorf("move the base items from %d in %s by %d: %w", storedEnd, playlistID, shift, err)
		}
	}
	for position := start; position < itemsEnd; position++ {
		item := items[position]
		row := generated.InsertBaseItemParams{ItemID: item.ItemID, PlaylistID: playlistID, Position: int64(position), VideoID: item.VideoID, IsPlaced: item.Placed}
		if err := tx.InsertBaseItem(ctx, row); err != nil {
			return fmt.Errorf("insert base item %s at %d in %s: %w", item.ItemID, position, playlistID, err)
		}
	}
	return nil
}

// lockMigrations takes an exclusive lock held for as long as migrations run,
// and returns the function that releases it.
//
// Two programs open this store — the server and each command under
// `api/cmd/` — and both migrate on the way in. goose offers a session lock for
// Postgres and none for SQLite, so without this each runs `Up` against the same
// file and a second one arriving mid-create fails on a schema that is half
// applied. The window is the first open of an empty database, which is exactly
// the moment `reset-enrichment`, the other program that opens this store, is
// most likely to be run beside a starting server.
//
// The lock is a file beside the database rather than a row in it, because the
// thing being serialized is the creation of the tables a row would live in.
// flock is advisory and released by the kernel if the holder dies, so a crash
// mid-migration leaves no lock to clear by hand.
func lockMigrations(path string) (func(), error) {
	file, err := os.OpenFile(path+".migrate.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the migration lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("take the migration lock: %w", err)
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, nil
}

// serverLockPoll is how often a waiting server tries the lock. A flock that
// blocks cannot hear a canceled context.
const serverLockPoll = 100 * time.Millisecond

// TakeServerLock waits until no other server holds the store at path, then
// holds it until release or until this process exits, however it exits. holder
// is written into the lock file for a waiting server to name. waiting hears
// once what the holder wrote, when the first try finds it held. The error wraps
// ctx's once ctx ends first.
//
// Only the server takes this lock, so two servers never sync one store and
// push the same planned writes to YouTube twice. The commands under `api/cmd/`
// take only the migration lock, and run beside a server. A flock reaches one
// kernel, so the database has to sit on a disk only one machine mounts. The
// file is never removed, because a server that removed it would lock a new
// file while another still held the old one.
func TakeServerLock(ctx context.Context, path, holder string, waiting func(heldBy string)) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create the database directory: %w", err)
	}
	lock := serverLockPath(path)
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the server lock: %w", err)
	}
	heldBy := ""
	for announced := false; ; announced = true {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = file.Close()
			return nil, fmt.Errorf("take the server lock %s: %w", lock, err)
		}
		if !announced {
			held, _ := os.ReadFile(lock)
			heldBy = strings.TrimSpace(string(held))
			waiting(heldBy)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, fmt.Errorf("the server lock %s is held by %s: %w", lock, heldBy, ctx.Err())
		case <-time.After(serverLockPoll):
		}
	}
	// A failed write leaves the lock held and only its holder unnamed.
	if file.Truncate(0) == nil {
		_, _ = file.WriteAt([]byte(holder+"\n"), 0)
	}
	return func() { _ = file.Close() }, nil
}

// serverLockPath is the file TakeServerLock locks for the store at path.
func serverLockPath(path string) string {
	return path + ".server.lock"
}

func migrate(ctx context.Context, db *sql.DB) error {
	fsys, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, fsys)
	if err != nil {
		return fmt.Errorf("prepare migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

func (s *Store) seed(ctx context.Context) error {
	for _, source := range tracklist.Sources {
		said, err := description(trackSources, source)
		if err == nil {
			err = s.Queries.UpsertTrackSource(ctx, generated.UpsertTrackSourceParams{Source: string(source), Label: said.Label, Description: said.Description})
		}
		if err != nil {
			return fmt.Errorf("seed track source %s: %w", source, err)
		}
	}
	for _, outcome := range syncOutcomes {
		if err := s.Queries.UpsertSyncOutcome(ctx, outcome); err != nil {
			return fmt.Errorf("seed sync outcome %s: %w", outcome.Outcome, err)
		}
	}
	for _, stage := range syncStages {
		if err := s.Queries.UpsertSyncStage(ctx, stage); err != nil {
			return fmt.Errorf("seed sync stage %s: %w", stage.Stage, err)
		}
	}
	for _, privacy := range youtube.Privacies {
		said, err := description(playlistPrivacies, privacy)
		if err == nil {
			err = s.Queries.UpsertPlaylistPrivacy(ctx, generated.UpsertPlaylistPrivacyParams{Privacy: privacy, Label: said.Label, Description: said.Description})
		}
		if err != nil {
			return fmt.Errorf("seed playlist privacy %s: %w", privacy, err)
		}
	}
	for _, outcome := range youtubeWriteOutcomes {
		if err := s.Queries.UpsertYouTubeWriteOutcome(ctx, outcome); err != nil {
			return fmt.Errorf("seed YouTube write outcome %s: %w", outcome.Outcome, err)
		}
	}
	for _, method := range youtubeWriteMethods {
		if err := s.Queries.UpsertYouTubeWriteMethod(ctx, method); err != nil {
			return fmt.Errorf("seed YouTube write method %s: %w", method.Method, err)
		}
	}
	for _, sort := range merge.Sorts {
		said, err := description(playlistSorts, sort)
		if err == nil {
			err = s.Queries.UpsertPlaylistSort(ctx, generated.UpsertPlaylistSortParams{Sort: string(sort), Label: said.Label, Description: said.Description})
		}
		if err != nil {
			return fmt.Errorf("seed playlist sort %s: %w", sort, err)
		}
	}
	return nil
}

// ItemWritesSince is whether a write to the items of the playlist playlistID
// settled later than youtube.ReadLag before readAt, or was sent then and has not
// settled, so that a read sent at readAt may not show it.
func ItemWritesSince(ctx context.Context, q *generated.Queries, playlistID string, readAt time.Time) (bool, error) {
	n, err := q.CountItemWritesAfter(ctx, generated.CountItemWritesAfterParams{
		PlaylistID: sql.NullString{String: playlistID, Valid: true},
		After:      sql.NullString{String: Timestamp(readAt.Add(-youtube.ReadLag)), Valid: true},
	})
	if err != nil {
		return false, fmt.Errorf("count the recent writes to the items of %s: %w", playlistID, err)
	}
	return n > 0, nil
}

// Timestamp is t as the store holds a time: UTC, to the second, in RFC 3339.
// Times held this way order as text.
func Timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// Write is a write about to be sent: its method, what it names, and when it is
// sent. PlaylistID is empty for a create, ItemID for a write naming no item, and
// VideoID for a write adding no video. EntryID is the entry of the server's
// order a write adds its video for, and 0 for a write adding none. Position is
// not valid for a write naming no position.
type Write struct {
	Method     string
	PlaylistID string
	ItemID     string
	VideoID    string
	EntryID    int64
	Position   sql.NullInt64
	SentAt     time.Time
}

// BeginWrite records w as pending, before it is sent, and returns its id.
func (tx *Tx) BeginWrite(ctx context.Context, w Write) (int64, error) {
	id, err := tx.InsertYouTubeWrite(ctx, generated.InsertYouTubeWriteParams{
		Method:     w.Method,
		PlaylistID: sql.NullString{String: w.PlaylistID, Valid: w.PlaylistID != ""},
		ItemID:     sql.NullString{String: w.ItemID, Valid: w.ItemID != ""},
		VideoID:    sql.NullString{String: w.VideoID, Valid: w.VideoID != ""},
		EntryID:    sql.NullInt64{Int64: w.EntryID, Valid: w.EntryID != 0},
		Position:   w.Position,
		SentTs:     Timestamp(w.SentAt),
		QuotaDate:  youtube.QuotaDate(w.SentAt),
	})
	if err != nil {
		return 0, fmt.Errorf("record the %s write before sending it: %w", w.Method, err)
	}
	return id, nil
}

// WriteOutcome is how a YouTube write that returned err ended.
func WriteOutcome(err error) string {
	switch {
	case err == nil:
		return WriteApplied
	case errors.Is(err, youtube.ErrQuotaSpent):
		return WriteQuotaSpent
	case errors.Is(err, youtube.ErrPlaylistNotFound), errors.Is(err, youtube.ErrItemNotFound):
		return WriteAbsent
	case errors.Is(err, youtube.ErrRefused):
		return WriteRefused
	default:
		return WriteUnanswered
	}
}

// Settlement is how a pending write ended.
type Settlement struct {
	WriteID int64
	// PlaylistID is the playlist the write named or created, and empty for a
	// create that returned none. ItemID is the item an insert made, and empty
	// for every other write, which keeps the item it named.
	PlaylistID string
	ItemID     string
	Outcome    string
	SettledAt  time.Time
	// Requests and Units are what the write's attempts cost.
	Requests, Units int64
	// Err is why the write did not apply, and nil for an applied one.
	Err error
}

// SettleWrite records how a pending write ended. It fails for a write that is
// not pending.
func (tx *Tx) SettleWrite(ctx context.Context, s Settlement) error {
	params := generated.SettleYouTubeWriteParams{
		WriteID:    s.WriteID,
		PlaylistID: sql.NullString{String: s.PlaylistID, Valid: s.PlaylistID != ""},
		ItemID:     sql.NullString{String: s.ItemID, Valid: s.ItemID != ""},
		Outcome:    s.Outcome,
		SettledTs:  sql.NullString{String: Timestamp(s.SettledAt), Valid: true},
		Requests:   sql.NullInt64{Int64: s.Requests, Valid: true},
		Units:      sql.NullInt64{Int64: s.Units, Valid: true},
	}
	if s.Err != nil {
		params.Error = sql.NullString{String: s.Err.Error(), Valid: true}
	}
	settled, err := tx.SettleYouTubeWrite(ctx, params)
	switch {
	case err != nil:
		return fmt.Errorf("settle write %d as %s: %w", s.WriteID, s.Outcome, err)
	case settled != 1:
		return fmt.Errorf("settle write %d as %s: no pending write has that id", s.WriteID, s.Outcome)
	}
	return nil
}

// WriteNewerThanRead is the method of the latest write to the playlist
// playlistID that a read sent at readAt may not show: one YouTube answered by
// making it, or by reporting the playlist absent, and that settled later than
// youtube.ReadLag before readAt. ok is false when no write did.
func WriteNewerThanRead(ctx context.Context, q *generated.Queries, playlistID string, readAt time.Time) (method string, ok bool, err error) {
	row, err := q.LatestPlaylistWriteSettledAfter(ctx, generated.LatestPlaylistWriteSettledAfterParams{
		PlaylistID:   sql.NullString{String: playlistID, Valid: true},
		SettledAfter: sql.NullString{String: Timestamp(readAt.Add(-youtube.ReadLag)), Valid: true},
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("read the latest write to playlist %s: %w", playlistID, err)
	}
	return row.Method, true, nil
}
