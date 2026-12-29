package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/datapointchris/ypl/api/store"
	"github.com/datapointchris/ypl/api/store/generated"
	"github.com/datapointchris/ypl/api/ytdlp"
)

// doorPauses keeps the yt-dlp door's pauses in the store, so a server
// restarted during a pause takes it up again.
type doorPauses struct {
	st *store.Store
}

func (p doorPauses) LatestPause(ctx context.Context) (ytdlp.Pause, bool, error) {
	row, err := p.st.Reads.LatestYtdlpPause(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return ytdlp.Pause{}, false, nil
	}
	if err != nil {
		return ytdlp.Pause{}, false, err
	}
	return ytdlp.Pause{At: row.PausedTs.Time, Until: row.UntilTs.Time, Cause: ytdlp.PauseCause(row.Cause), Error: row.Error}, true, nil
}

func (p doorPauses) RecordPause(ctx context.Context, pause ytdlp.Pause) error {
	return p.st.InTx(ctx, func(tx *store.Tx) error {
		return tx.InsertYtdlpPause(ctx, generated.InsertYtdlpPauseParams{
			PausedTs: store.Time(pause.At),
			UntilTs:  store.Time(pause.Until),
			Cause:    string(pause.Cause),
			Error:    pause.Error,
		})
	})
}
