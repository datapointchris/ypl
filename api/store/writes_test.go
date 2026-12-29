package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/datapointchris/ypl/api/store"
	"github.com/datapointchris/ypl/api/youtube"
)

// sent is 22:00:00 Pacific on 2026-09-17, which is already the 18th in UTC.
var sent = time.Date(2026, 9, 18, 5, 0, 0, 0, time.UTC)

func TestOpenSeedsTheYouTubeWriteAndPlaylistVocabularies(t *testing.T) {
	st := open(t)
	for table, want := range map[string]int{
		"youtube_write_outcomes": store.WriteOutcomeCount,
		"youtube_write_methods":  store.WriteMethodCount,
		"playlist_sorts":         store.PlaylistSortCount,
	} {
		if n := count(t, st, table); n != want {
			t.Errorf("%s = %d rows, want %d", table, n, want)
		}
	}
}

// begin records w as pending.
func begin(st *store.Store, w store.Write) (int64, error) {
	ctx := context.Background()
	var id int64
	err := st.InTx(ctx, func(tx *store.Tx) error {
		var err error
		id, err = tx.BeginWrite(ctx, w)
		return err
	})
	return id, err
}

// settle records a write of method to playlist, sent at sent, settled as
// outcome at settledAt.
func settle(t *testing.T, st *store.Store, method, playlist, outcome string, settledAt time.Time) {
	t.Helper()
	ctx := context.Background()
	id, err := begin(st, store.Write{Method: method, PlaylistID: playlist, SentAt: sent})
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	var cause error
	if outcome != store.WriteApplied {
		cause = errors.New("YouTube said no")
	}
	err = st.InTx(ctx, func(tx *store.Tx) error {
		return tx.SettleWrite(ctx, store.Settlement{WriteID: id, PlaylistID: playlist, Outcome: outcome, SettledAt: settledAt, Requests: 1, Units: 50, Err: cause})
	})
	if err != nil {
		t.Fatalf("SettleWrite as %s: %v", outcome, err)
	}
}

func TestAWriteIsRecordedPendingAndSettlesOnce(t *testing.T) {
	st := open(t)
	ctx := context.Background()

	id, err := begin(st, store.Write{Method: youtube.MethodPlaylistsInsert, SentAt: sent})
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	pending, err := st.Queries.GetYouTubeWrite(ctx, id)
	if err != nil || pending.Outcome != store.WritePending || pending.PlaylistID.Valid || !pending.SentTs.Equal(sent) || pending.QuotaDate != "2026-09-17" || pending.Units.Valid {
		t.Fatalf("pending write = %+v, %v, want it pending on the Pacific date with no playlist or cost", pending, err)
	}

	settlement := store.Settlement{WriteID: id, PlaylistID: "PLnew", Outcome: store.WriteApplied, SettledAt: sent.Add(time.Second), Requests: 2, Units: 100}
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SettleWrite(ctx, settlement) }); err != nil {
		t.Fatalf("SettleWrite: %v", err)
	}
	settled, err := st.Queries.GetYouTubeWrite(ctx, id)
	if err != nil || settled.Outcome != store.WriteApplied || settled.PlaylistID.String != "PLnew" || !settled.SettledTs.Time.Equal(sent.Add(time.Second)) || settled.Requests.Int64 != 2 || settled.Units.Int64 != 100 || settled.Error.Valid {
		t.Fatalf("settled write = %+v, %v, want it applied to PLnew at 05:00:01 UTC costing 2 requests and 100 units", settled, err)
	}

	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SettleWrite(ctx, settlement) }); err == nil {
		t.Fatal("a second SettleWrite succeeded, want it refused")
	}
}

// An insert names its video, its entry and its position, and learns its item
// when it settles. A move names its item as it begins, and settling keeps it.
func TestAnItemWriteRecordsWhatItNamed(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	insert, err := begin(st, store.Write{Method: youtube.MethodPlaylistItemsInsert, PlaylistID: "PLA", VideoID: "a", EntryID: 7, Position: sql.NullInt64{Int64: 2, Valid: true}, SentAt: sent})
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	move, err := begin(st, store.Write{Method: youtube.MethodPlaylistItemsUpdate, PlaylistID: "PLA", ItemID: "i1", Position: sql.NullInt64{Int64: 0, Valid: true}, SentAt: sent})
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	err = st.InTx(ctx, func(tx *store.Tx) error {
		if err := tx.SettleWrite(ctx, store.Settlement{WriteID: insert, PlaylistID: "PLA", ItemID: "i9", Outcome: store.WriteApplied, SettledAt: sent, Requests: 1, Units: 50}); err != nil {
			return err
		}
		return tx.SettleWrite(ctx, store.Settlement{WriteID: move, PlaylistID: "PLA", Outcome: store.WriteApplied, SettledAt: sent, Requests: 1, Units: 50})
	})
	if err != nil {
		t.Fatalf("SettleWrite: %v", err)
	}
	if row, err := st.Queries.GetYouTubeWrite(ctx, insert); err != nil || row.VideoID.String != "a" || row.EntryID.Int64 != 7 || row.Position.Int64 != 2 || row.ItemID.String != "i9" {
		t.Errorf("insert = %+v, %v, want video a for entry 7 at 2 made as item i9", row, err)
	}
	if row, err := st.Queries.GetYouTubeWrite(ctx, move); err != nil || row.ItemID.String != "i1" || !row.Position.Valid || row.Position.Int64 != 0 || row.VideoID.Valid || row.EntryID.Valid {
		t.Errorf("move = %+v, %v, want item i1 to 0 and no video or entry", row, err)
	}
}

// Only a write that did not apply carries why, so an outcome and its error
// cannot disagree.
func TestAWriteSettledWithAnErrorItsOutcomeContradictsIsRefused(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	cases := map[string]store.Settlement{
		"applied with an error":   {Outcome: store.WriteApplied, Err: errors.New("no")},
		"refused without a cause": {Outcome: store.WriteRefused},
		"settled as pending":      {Outcome: store.WritePending},
	}
	for name, settlement := range cases {
		id, err := begin(st, store.Write{Method: youtube.MethodPlaylistsDelete, PlaylistID: "PLA", SentAt: sent})
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		settlement.WriteID, settlement.SettledAt = id, sent
		if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SettleWrite(ctx, settlement) }); err == nil {
			t.Errorf("%s: SettleWrite succeeded, want the row refused", name)
		}
	}
	if _, err := begin(st, store.Write{Method: "playlists.rename", PlaylistID: "PLA", SentAt: sent}); err == nil {
		t.Error("a write of a method the vocabulary does not hold was recorded")
	}
}

func TestWriteNewerThanReadFindsOnlyAnAnsweredWriteWithinTheLag(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	answered := sent.Add(time.Second)
	settle(t, st, youtube.MethodPlaylistsUpdate, "PLA", store.WriteApplied, answered)
	settle(t, st, youtube.MethodPlaylistsDelete, "PLB", store.WriteAbsent, answered)
	settle(t, st, youtube.MethodPlaylistsUpdate, "PLC", store.WriteRefused, answered)
	settle(t, st, youtube.MethodPlaylistsUpdate, "PLD", store.WriteUnanswered, answered)
	if _, err := begin(st, store.Write{Method: youtube.MethodPlaylistsUpdate, PlaylistID: "PLE", SentAt: sent}); err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	settle(t, st, youtube.MethodPlaylistsUpdate, "PLF", store.WriteApplied, answered)
	settle(t, st, youtube.MethodPlaylistsDelete, "PLF", store.WriteApplied, answered.Add(time.Second))
	settle(t, st, youtube.MethodPlaylistItemsInsert, "PLG", store.WriteApplied, answered)

	cases := []struct {
		playlist string
		readAt   time.Time
		method   string
	}{
		{"PLA", answered.Add(-time.Hour), youtube.MethodPlaylistsUpdate},
		{"PLA", answered.Add(youtube.ReadLag - time.Second), youtube.MethodPlaylistsUpdate},
		{"PLA", answered.Add(youtube.ReadLag), ""},
		{"PLB", answered, youtube.MethodPlaylistsDelete},
		{"PLC", answered, ""},
		{"PLD", answered, ""},
		{"PLE", answered, ""},
		{"PLF", answered, youtube.MethodPlaylistsDelete},
		{"PLG", answered, ""},
		{"PLZ", answered, ""},
	}
	for _, c := range cases {
		method, ok, err := store.WriteNewerThanRead(ctx, st.Queries, c.playlist, c.readAt)
		if err != nil || method != c.method || ok != (c.method != "") {
			t.Errorf("WriteNewerThanRead(%s, read %s) = %q, %v, %v, want %q", c.playlist, c.readAt.Sub(answered), method, ok, err, c.method)
		}
	}
}

// An item write whatever its outcome, settled or still pending, holds back a
// read within the lag of it. A playlist write does not.
func TestItemWritesSinceSeesEveryItemWriteWithinTheLag(t *testing.T) {
	st := open(t)
	ctx := context.Background()
	answered := sent.Add(time.Second)
	settle(t, st, youtube.MethodPlaylistItemsInsert, "PLA", store.WriteRefused, answered)
	settle(t, st, youtube.MethodPlaylistsUpdate, "PLB", store.WriteApplied, answered)
	if _, err := begin(st, store.Write{Method: youtube.MethodPlaylistItemsDelete, PlaylistID: "PLC", ItemID: "i1", SentAt: sent}); err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	cases := []struct {
		playlist string
		readAt   time.Time
		want     bool
	}{
		{"PLA", answered.Add(youtube.ReadLag - time.Second), true},
		{"PLA", answered.Add(youtube.ReadLag), false},
		{"PLB", answered, false},
		{"PLC", sent.Add(youtube.ReadLag - time.Second), true},
		{"PLC", sent.Add(youtube.ReadLag), false},
		{"PLZ", answered, false},
	}
	for _, c := range cases {
		if got, err := store.ItemWritesSince(ctx, st.Queries, c.playlist, c.readAt); err != nil || got != c.want {
			t.Errorf("ItemWritesSince(%s, read %s after sending) = %v, %v, want %v", c.playlist, c.readAt.Sub(sent), got, err, c.want)
		}
	}
}
