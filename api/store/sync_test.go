package store_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/datapointchris/ypl/api/store"
	"github.com/datapointchris/ypl/api/store/generated"
	"github.com/datapointchris/ypl/api/youtube"
)

// withPlaylist is a store holding the playlist PLA and the videos a, b and c.
func withPlaylist(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	st := open(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := st.InTx(ctx, func(tx *store.Tx) error {
			return tx.UpsertAvailableVideo(ctx, generated.UpsertAvailableVideoParams{VideoID: id, Title: "Video " + id, ChannelTitle: "Channel"})
		}); err != nil {
			t.Fatalf("upsert video %s: %v", id, err)
		}
	}
	playlist := generated.UpsertPlaylistParams{PlaylistID: "PLA", Title: "A", Description: "", Privacy: "private"}
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.UpsertPlaylist(ctx, playlist) }); err != nil {
		t.Fatalf("upsert playlist: %v", err)
	}
	return st
}

// replaceEntries sets the playlist's order to entries at the revision it holds.
func replaceEntries(t *testing.T, st *store.Store, playlist string, entries ...store.Entry) error {
	t.Helper()
	ctx := context.Background()
	return st.InTx(ctx, func(tx *store.Tx) error {
		state, err := tx.GetPlaylistState(ctx, playlist)
		if err != nil {
			return err
		}
		_, err = tx.ReplaceOrder(ctx, playlist, state.Revision, entries)
		return err
	})
}

// refuseWrite records a refused push write to the playlist and holds its push
// on it, returning the write's id.
func refuseWrite(t *testing.T, st *store.Store, playlist string) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	err := st.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if id, err = tx.BeginWrite(ctx, store.Write{Method: youtube.MethodPlaylistItemsDelete, PlaylistID: playlist, ItemID: "i1", SentAt: sent}); err != nil {
			return err
		}
		if err := tx.SettleWrite(ctx, store.Settlement{WriteID: id, PlaylistID: playlist, Outcome: store.WriteRefused, SettledAt: sent, Requests: 1, Units: 50, Err: errors.New("forbidden")}); err != nil {
			return err
		}
		return tx.SetRefusedWrite(ctx, generated.SetRefusedWriteParams{PlaylistID: playlist, RefusedWriteID: sql.NullInt64{Int64: id, Valid: true}})
	})
	if err != nil {
		t.Fatalf("refuse a write to %s: %v", playlist, err)
	}
	return id
}

func state(t *testing.T, st *store.Store, playlist string) generated.GetPlaylistStateRow {
	t.Helper()
	row, err := st.Reads.GetPlaylistState(context.Background(), playlist)
	if err != nil {
		t.Fatalf("read the state of %s: %v", playlist, err)
	}
	return row
}

func entries(t *testing.T, st *store.Store, playlist string) []store.Entry {
	t.Helper()
	held, err := store.Entries(context.Background(), st.Reads, playlist)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	return held
}

func TestOpenSeedsTheSyncOutcomesAndPlaylistPrivacies(t *testing.T) {
	st := open(t)
	if n := count(t, st, "sync_outcomes"); n != store.SyncOutcomeCount {
		t.Errorf("sync outcomes = %d, want %d", n, store.SyncOutcomeCount)
	}
	if n := count(t, st, "playlist_privacies"); n != store.PlaylistPrivacyCount {
		t.Errorf("playlist privacies = %d, want %d", n, store.PlaylistPrivacyCount)
	}
}

// A replacement keeps the id of each entry it names, and gives a new entry the
// next id.
func TestReplaceOrderReplacesTheWholeOrderAndKeepsEachEntrysID(t *testing.T) {
	st := withPlaylist(t)
	if err := replaceEntries(t, st, "PLA", store.Entry{VideoID: "a", ItemID: "i1"}, store.Entry{VideoID: "b"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	first := entries(t, st, "PLA")
	if len(first) != 2 || first[0].ID == 0 || first[1].ID == first[0].ID || first[0].ItemID != "i1" || first[1].ItemID != "" {
		t.Fatalf("entries = %+v, want a with item i1 and a pending b, each with an id", first)
	}

	second := []store.Entry{{ID: first[1].ID, VideoID: "b", ItemID: "i2"}, {VideoID: "a"}}
	if err := replaceEntries(t, st, "PLA", second...); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got := entries(t, st, "PLA")
	if len(got) != 2 || got[0] != second[0] || got[1].VideoID != "a" || got[1].ItemID != "" || got[1].ID == 0 || got[1].ID == first[1].ID {
		t.Fatalf("entries = %+v, want b keeping its id with item i2, then a pending a with a new id", got)
	}
}

// A replacement naming a video the store does not hold, or an item another
// entry holds, rolls back, so the playlist keeps the order it had.
func TestAnEntryTheStoreCannotHoldKeepsThePreviousOrder(t *testing.T) {
	st := withPlaylist(t)
	if err := replaceEntries(t, st, "PLA", store.Entry{VideoID: "a", ItemID: "i1"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	for name, replacement := range map[string][]store.Entry{
		"an unknown video": {{VideoID: "b", ItemID: "i2"}, {VideoID: "missing"}},
		"one item twice":   {{VideoID: "b", ItemID: "i2"}, {VideoID: "c", ItemID: "i2"}},
	} {
		if err := replaceEntries(t, st, "PLA", replacement...); err == nil {
			t.Errorf("stored entries holding %s", name)
		}
	}
	if got := entries(t, st, "PLA"); len(got) != 1 || got[0].ItemID != "i1" {
		t.Fatalf("entries after the failed replacements = %+v, want i1 alone", got)
	}
}

// The revision counts a change to the order of the videos. An entry taking the
// item a push made leaves it, and a change made at an older revision changes
// nothing.
func TestReplaceOrderCountsAChangeToTheOrderOfTheVideos(t *testing.T) {
	st := withPlaylist(t)
	ctx := context.Background()
	replace := func(revision int64, entries ...store.Entry) (int64, error) {
		var left int64
		err := st.InTx(ctx, func(tx *store.Tx) error {
			var err error
			left, err = tx.ReplaceOrder(ctx, "PLA", revision, entries)
			return err
		})
		return left, err
	}
	if revision, err := replace(1, store.Entry{VideoID: "a", ItemID: "i1"}, store.Entry{VideoID: "b"}); err != nil || revision != 2 {
		t.Fatalf("a new order = revision %d, %v, want 2", revision, err)
	}
	held := entries(t, st, "PLA")
	held[1].ItemID = "i2"
	if revision, err := replace(2, held...); err != nil || revision != 2 {
		t.Fatalf("an entry taking its item = revision %d, %v, want 2 kept", revision, err)
	}
	if revision, err := replace(2, held...); err != nil || revision != 2 {
		t.Fatalf("the same order = revision %d, %v, want 2 kept", revision, err)
	}
	if _, err := replace(1, held[1], held[0]); !errors.Is(err, store.ErrRevisionMoved) {
		t.Fatalf("a change of the videos' order at revision 1 = %v, want store.ErrRevisionMoved", err)
	}
	if _, err := replace(1, store.Entry{ID: held[0].ID, VideoID: "a", ItemID: "i9"}, held[1]); !errors.Is(err, store.ErrRevisionMoved) {
		t.Fatalf("a change of an entry's item at revision 1 = %v, want store.ErrRevisionMoved", err)
	}
	if got := entries(t, st, "PLA"); !slices.Equal(got, held) || state(t, st, "PLA").Revision != 2 {
		t.Fatalf("after the stale change the order is %+v at %d, want %+v at 2", got, state(t, st, "PLA").Revision, held)
	}
}

// Each step is what a push write or a read leaves: every position rewritten
// with an item moving, an insert and then a delete in the middle beside rows
// that stay, and a shorter base.
func TestReplaceBaseLeavesTheBaseItWasGiven(t *testing.T) {
	st := withPlaylist(t)
	ctx := context.Background()
	i1, i2, i3, i4 := store.BaseItem{ItemID: "i1", VideoID: "a"}, store.BaseItem{ItemID: "i2", VideoID: "b"}, store.BaseItem{ItemID: "i3", VideoID: "a"}, store.BaseItem{ItemID: "i4", VideoID: "c", Placed: true}
	placed2 := store.BaseItem{ItemID: "i2", VideoID: "b", Placed: true}
	for _, items := range [][]store.BaseItem{{i1, i2}, {placed2, i3}, {placed2, i4, i3}, {placed2, i3}, {i3}} {
		if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.ReplaceBase(ctx, "PLA", items) }); err != nil {
			t.Fatalf("replace the base with %v: %v", items, err)
		}
		if got, err := store.Base(ctx, st.Reads, "PLA"); err != nil || !slices.Equal(got, items) {
			t.Fatalf("base = %v, %v, want %v", got, err, items)
		}
	}
}

// A push write YouTube refused holds until the base's items or the videos'
// order change. The same items with other placements, and the same order, keep
// it.
func TestAChangeToTheBaseOrTheOrderReleasesTheRefusedWrite(t *testing.T) {
	ctx := context.Background()
	base := []store.BaseItem{{ItemID: "i1", VideoID: "a"}, {ItemID: "i2", VideoID: "b"}}
	// Each change is made to the order held, at the revision it is at.
	cases := []struct {
		name     string
		change   func(tx *store.Tx, order []store.Entry, revision int64) error
		released bool
	}{
		{"the same base", func(tx *store.Tx, _ []store.Entry, _ int64) error { return tx.ReplaceBase(ctx, "PLA", base) }, false},
		{"the same items placed", func(tx *store.Tx, _ []store.Entry, _ int64) error {
			return tx.ReplaceBase(ctx, "PLA", []store.BaseItem{{ItemID: "i1", VideoID: "a", Placed: true}, {ItemID: "i2", VideoID: "b"}})
		}, false},
		{"another item", func(tx *store.Tx, _ []store.Entry, _ int64) error {
			return tx.ReplaceBase(ctx, "PLA", []store.BaseItem{{ItemID: "i1", VideoID: "a"}})
		}, true},
		{"the same order", func(tx *store.Tx, order []store.Entry, revision int64) error {
			_, err := tx.ReplaceOrder(ctx, "PLA", revision, order)
			return err
		}, false},
		{"another order", func(tx *store.Tx, order []store.Entry, revision int64) error {
			_, err := tx.ReplaceOrder(ctx, "PLA", revision, []store.Entry{order[1], order[0]})
			return err
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := withPlaylist(t)
			if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.ReplaceBase(ctx, "PLA", base) }); err != nil {
				t.Fatalf("replace the base: %v", err)
			}
			if err := replaceEntries(t, st, "PLA", store.Entry{VideoID: "a", ItemID: "i1"}, store.Entry{VideoID: "b", ItemID: "i2"}); err != nil {
				t.Fatalf("replace the order: %v", err)
			}
			refused := refuseWrite(t, st, "PLA")
			order, revision := entries(t, st, "PLA"), state(t, st, "PLA").Revision
			if err := st.InTx(ctx, func(tx *store.Tx) error { return c.change(tx, order, revision) }); err != nil {
				t.Fatalf("change: %v", err)
			}
			held := state(t, st, "PLA").RefusedWriteID
			if c.released && held.Valid || !c.released && held.Int64 != refused {
				t.Fatalf("refused write = %+v after the change, want write %d released %v", held, refused, c.released)
			}
		})
	}
}

func TestDeletingAPlaylistDeletesItsEntriesAndBase(t *testing.T) {
	st := withPlaylist(t)
	ctx := context.Background()
	if err := replaceEntries(t, st, "PLA", store.Entry{VideoID: "a", ItemID: "i1"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.ReplaceBase(ctx, "PLA", []store.BaseItem{{ItemID: "i1", VideoID: "a"}})
	}); err != nil {
		t.Fatalf("replace the base: %v", err)
	}
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.DeletePlaylist(ctx, "PLA") }); err != nil {
		t.Fatalf("delete playlist: %v", err)
	}
	if n, m := count(t, st, "playlist_entries"), count(t, st, "base_items"); n != 0 || m != 0 {
		t.Fatalf("%d entries and %d base items after the playlist was deleted, want none", n, m)
	}
}

func TestARevisionCountsOnlyFromTheRevisionHeld(t *testing.T) {
	st := withPlaylist(t)
	ctx := context.Background()
	held, err := st.Reads.GetPlaylistState(ctx, "PLA")
	if err != nil || held.Revision != 1 || held.Sort != store.SortManual || held.UnansweredWriteID.Valid || held.RefusedWriteID.Valid {
		t.Fatalf("a new playlist's state = %+v, %v, want revision 1, sorted manually, with no write unanswered or refused", held, err)
	}
	bump := func() (n int64) {
		t.Helper()
		if err := st.InTx(ctx, func(tx *store.Tx) (err error) {
			n, err = tx.BumpRevision(ctx, generated.BumpRevisionParams{PlaylistID: "PLA", Revision: 1})
			return err
		}); err != nil {
			t.Fatalf("BumpRevision from 1: %v", err)
		}
		return n
	}
	if n := bump(); n != 1 {
		t.Fatalf("BumpRevision from 1 = %d, want 1 row", n)
	}
	if n := bump(); n != 0 {
		t.Fatalf("BumpRevision from 1 again = %d, want no row, since the playlist is at 2", n)
	}
}

// Each stored track takes what this release's parser makes of the text it was
// read from, whatever an older parser made of it, and each tracklist written
// title first is read the right way round.
func TestRederiveBringsEveryStoredTrackToThisParser(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	for _, statement := range []string{
		`INSERT INTO videos (video_id, title, channel_title, is_unavailable) VALUES
			('a', 'A', 'C', FALSE), ('w', 'W', 'C', FALSE), ('t', 'T', 'C', FALSE), ('m', 'M', 'C', FALSE),
			('u', 'U', 'C', FALSE)`,
		// w credits five artists, and t names four of them as titles: t is
		// written title first, but for its fifth line, which names an artist
		// w credits as its artist. Only t credits Ada, and only once it is read
		// the right way round, which is what makes u's fourth known title. m
		// names five of them as titles and three as artists, too few more for a
		// list read the wrong way round.
		`INSERT INTO tracks (video_id, position, artist, title, raw_text, source) VALUES
			('w', 1, 'Monolink', 'Return To Oz', 'Monolink - Return To Oz', 'chapter'),
			('w', 2, 'Worakls', 'Nocturne', 'Worakls - Nocturne', 'chapter'),
			('w', 3, 'Rohne', 'Kiara', 'Rohne - Kiara', 'chapter'),
			('w', 4, 'Ben Bohmer', 'Hear Me', 'Ben Bohmer - Hear Me', 'chapter'),
			('w', 5, 'Stephan Bodzin', 'Birth', 'Stephan Bodzin - Birth', 'chapter'),
			('t', 1, 'Laura', 'Monolink', 'Laura - Monolink', 'chapter'),
			('t', 2, 'Father Ocean', 'Worakls', 'Father Ocean - Worakls', 'chapter'),
			('t', 3, 'Salzburg', 'Rohne', 'Salzburg - Rohne', 'chapter'),
			('t', 4, 'Flicker', 'Ben Böhmer (Extended Mix)', 'Flicker - Ben Böhmer (Extended Mix)', 'chapter'),
			('t', 5, 'Stephan Bodzin', 'Singularity', 'Stephan Bodzin - Singularity', 'chapter'),
			('t', 6, 'Kiara', 'Ada', 'Kiara - Ada', 'chapter'),
			('u', 1, 'One', 'Ada', 'One - Ada', 'chapter'),
			('u', 2, 'Two', 'Monolink', 'Two - Monolink', 'chapter'),
			('u', 3, 'Three', 'Worakls', 'Three - Worakls', 'chapter'),
			('u', 4, 'Four', 'Rohne', 'Four - Rohne', 'chapter'),
			('m', 1, 'Worakls', 'Monolink', 'Worakls - Monolink', 'chapter'),
			('m', 2, 'Rohne', 'Ben Bohmer', 'Rohne - Ben Bohmer', 'chapter'),
			('m', 3, 'Monolink', 'Rohne', 'Monolink - Rohne', 'chapter'),
			('m', 4, 'Xyzzy', 'Worakls', 'Xyzzy - Worakls', 'chapter'),
			('m', 5, 'Plugh', 'Stephan Bodzin', 'Plugh - Stephan Bodzin', 'chapter')`,
		`INSERT INTO tracks (video_id, position, artist, title, raw_text, source) VALUES
			('a', 1, '• Baby Run', 'Jimi Jules', '00:00 • Baby Run - Jimi Jules', 'comment'),
			('a', 2, NULL, '• Superman', '14:47 • Superman', 'comment'),
			('a', 3, '*NSYNC', 'Bye Bye Bye', '20:00 *NSYNC - Bye Bye Bye', 'comment'),
			('a', 4, '• ID', 'ID', '30:00 • ID - ID', 'comment'),
			('a', 5, '• 1. Caribou', 'Odessa', '40:00 • 1. Caribou - Odessa', 'comment'),
			('a', 6, '️ Baby Run', 'Jimi Jules', '50:00 ▶️ Baby Run - Jimi Jules', 'comment')`,
	} {
		if _, err := st.Pool().Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := st.Rederive(ctx); err != nil {
		t.Fatalf("Rederive: %v", err)
	}

	tracks, err := st.Reads.ListTracks(ctx, "a")
	if err != nil || len(tracks) != 6 {
		t.Fatalf("tracks of a = %+v, %v, want the six stored", tracks, err)
	}
	var got []string
	for _, track := range tracks {
		got = append(got, track.Artist.String+" - "+track.Title)
	}
	want := []string{
		"Baby Run - Jimi Jules", " - Superman", "*NSYNC - Bye Bye Bye",
		" - ID", "Caribou - Odessa", "Baby Run - Jimi Jules",
	}
	if !slices.Equal(got, want) {
		t.Errorf("tracks = %q, want %q: markers, an unidentified artist and a track number gone, an asterisk in a name kept", got, want)
	}

	oriented, err := st.Reads.ListTracks(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, track := range oriented {
		got = append(got, track.Artist.String+" - "+track.Title)
	}
	want = []string{
		"Monolink - Laura", "Worakls - Father Ocean", "Rohne - Salzburg",
		"Ben Böhmer - Flicker (Extended Mix)", "Stephan Bodzin - Singularity", "Ada - Kiara",
	}
	if !slices.Equal(got, want) {
		t.Errorf("tracks of t = %q, want %q: read artist first, its annotation on the title, its artist-first line as written", got, want)
	}
	for video, artist := range map[string]string{"w": "Monolink", "m": "Worakls", "u": "Ada"} {
		if first, err := st.Reads.ListTracks(ctx, video); err != nil || first[0].Artist.String != artist {
			t.Errorf("tracks of %s = %+v, %v, want %s's first", video, first, err, artist)
		}
	}
}

func TestAPlaylistWithAnUnknownPrivacyIsRefused(t *testing.T) {
	st := open(t)
	err := st.InTx(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertPlaylist(context.Background(), generated.UpsertPlaylistParams{PlaylistID: "PLA", Title: "A", Privacy: "someFuturePrivacy"})
	})
	if err == nil {
		t.Fatal("stored a playlist with a privacy the vocabulary does not hold")
	}
}

func TestAReadOfAnUnavailableVideoKeepsItsStoredTitle(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.SeedVideo(ctx, generated.SeedVideoParams{
			VideoID: "v1", Title: "A Mix", ChannelTitle: "A Channel", Description: sql.NullString{String: "tracklist", Valid: true},
		})
	}); err != nil {
		t.Fatalf("import: %v", err)
	}

	if err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.UpsertUnavailableVideo(ctx, generated.UpsertUnavailableVideoParams{VideoID: "v1", Title: "Private video"})
	}); err != nil {
		t.Fatalf("upsert unavailable: %v", err)
	}
	got, err := st.Reads.GetVideo(ctx, "v1")
	if err != nil || got.Title != "A Mix" || got.ChannelTitle != "A Channel" || !got.IsUnavailable {
		t.Fatalf("video %+v, %v, want A Mix by A Channel marked unavailable", got, err)
	}

	if err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.UpsertAvailableVideo(ctx, generated.UpsertAvailableVideoParams{VideoID: "v1", Title: "A Mix, Renamed", ChannelTitle: "A Channel"})
	}); err != nil {
		t.Fatalf("upsert available: %v", err)
	}
	got, err = st.Reads.GetVideo(ctx, "v1")
	if err != nil || got.Title != "A Mix, Renamed" || got.IsUnavailable || got.Description.String != "tracklist" {
		t.Fatalf("video %+v, %v, want the new title, available, with its description kept", got, err)
	}
}

func TestAnUnavailableVideoTheStoreHasNeverSeenTakesTheReadTitle(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.UpsertUnavailableVideo(ctx, generated.UpsertUnavailableVideoParams{VideoID: "v1", Title: "Deleted video"})
	}); err != nil {
		t.Fatalf("upsert unavailable: %v", err)
	}
	got, err := st.Reads.GetVideo(ctx, "v1")
	if err != nil || got.Title != "Deleted video" || got.ChannelTitle != "" || !got.IsUnavailable {
		t.Fatalf("video %+v, %v, want Deleted video with no channel, unavailable", got, err)
	}
}

func TestQuotaRefusalsCountOnlyTheirDate(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	runs := []struct {
		date    string
		outcome string
	}{
		{"2026-09-16", store.OutcomeQuotaSpent},
		{"2026-09-17", store.OutcomeOK},
		{"2026-09-17", store.OutcomePartial},
	}
	for _, run := range runs {
		day, err := time.Parse(time.DateOnly, run.date)
		if err != nil {
			t.Fatal(err)
		}
		err = st.InTx(ctx, func(tx *store.Tx) error {
			_, err := tx.InsertSyncRun(ctx, generated.InsertSyncRunParams{
				StartedTs: store.Time(day.Add(8 * time.Hour)), FinishedTs: store.Time(day.Add(8*time.Hour + time.Minute)), QuotaDate: run.date, Outcome: run.outcome,
			})
			return err
		})
		if err != nil {
			t.Fatalf("insert run: %v", err)
		}
	}
	if spent, err := st.Reads.CountQuotaSpentRuns(ctx, "2026-09-17"); err != nil || spent != 0 {
		t.Errorf("quota refusals on 2026-09-17 = %d, %v, want 0", spent, err)
	}
	if spent, err := st.Reads.CountQuotaSpentRuns(ctx, "2026-09-16"); err != nil || spent != 1 {
		t.Errorf("quota refusals on 2026-09-16 = %d, %v, want 1", spent, err)
	}
}

func TestARunWithAnUnknownOutcomeIsRefused(t *testing.T) {
	st := open(t)
	err := st.InTx(context.Background(), func(tx *store.Tx) error {
		_, err := tx.InsertSyncRun(context.Background(), generated.InsertSyncRunParams{
			StartedTs: store.Time(sent), FinishedTs: store.Time(sent.Add(time.Minute)), QuotaDate: "2026-09-17", Outcome: "unseeded",
		})
		return err
	})
	if err == nil {
		t.Fatal("stored a run with an outcome the vocabulary does not hold")
	}
}
