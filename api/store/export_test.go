package store

import "github.com/jackc/pgx/v5/pgxpool"

// What the tests in store_test read of the package's own state.
var (
	TrackSourceCount     = len(trackSources)
	SyncOutcomeCount     = len(syncOutcomes)
	PlaylistPrivacyCount = len(playlistPrivacies)
	WriteOutcomeCount    = len(youtubeWriteOutcomes)
	WriteMethodCount     = len(youtubeWriteMethods)
	PlaylistSortCount    = len(playlistSorts)
)

// Pool is the store's connection pool, for a test's statement that no query
// holds.
func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}
