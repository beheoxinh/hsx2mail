// Package message provides message management functionality
package message

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/beheoxinh/hsx2mail/internal/logging"
)

// FTSIndexer handles background indexing of messages for full-text search
type FTSIndexer struct {
	db       *sql.DB
	mu       sync.Mutex
	indexing map[string]bool // folderID -> currently indexing

	// Callbacks for progress reporting
	onProgress func(folderID string, indexed, total int)
	onComplete func(folderID string)
}

// NewFTSIndexer creates a new FTS indexer
func NewFTSIndexer(db *sql.DB) *FTSIndexer {
	return &FTSIndexer{
		db:       db,
		indexing: make(map[string]bool),
	}
}

// SetProgressCallback sets the callback for progress updates
func (f *FTSIndexer) SetProgressCallback(cb func(folderID string, indexed, total int)) {
	f.onProgress = cb
}

// SetCompleteCallback sets the callback for indexing completion
func (f *FTSIndexer) SetCompleteCallback(cb func(folderID string)) {
	f.onComplete = cb
}

// IndexAllFolders ensures the FTS5 index and fts_index_status are consistent
// across all folders. Because messages_fts triggers keep the FTS index updated
// on every insert/update/delete, a healthy database only reconciles status rows
// without rewriting any FTS B-tree segments.
func (f *FTSIndexer) IndexAllFolders(ctx context.Context) error {
	logging.Info().Msg("Checking FTS index consistency for all folders")

	var msgCount, ftsCount int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&msgCount); err != nil {
		return fmt.Errorf("failed to count messages: %w", err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts_docsize`).Scan(&ftsCount); err != nil {
		// Fallback to per-folder check if shadow table is unavailable.
		ftsCount = -1
	}

	if ftsCount != msgCount {
		logging.Info().
			Int("messages", msgCount).
			Int("ftsDocs", ftsCount).
			Msg("FTS count mismatch detected, rebuilding FTS index")
		if _, err := f.db.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("failed to rebuild FTS index: %w", err)
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('optimize')`); err != nil {
			logging.Debug().Err(err).Msg("FTS optimize after rebuild failed")
		}
	}

	return f.syncFolderIndexStatuses(ctx)
}

func (f *FTSIndexer) syncFolderIndexStatuses(ctx context.Context) error {
	rows, err := f.db.QueryContext(ctx, `
		SELECT f.id, COALESCE(COUNT(m.id), 0)
		FROM folders f
		LEFT JOIN messages m ON m.folder_id = f.id
		GROUP BY f.id
	`)
	if err != nil {
		return fmt.Errorf("failed to query folder message counts: %w", err)
	}
	type folderCount struct {
		id    string
		count int
	}
	var counts []folderCount
	for rows.Next() {
		var fc folderCount
		if err := rows.Scan(&fc.id, &fc.count); err != nil {
			rows.Close()
			return fmt.Errorf("failed to scan folder count: %w", err)
		}
		counts = append(counts, fc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("failed to iterate folder counts: %w", err)
	}
	rows.Close()

	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin FTS status transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO fts_index_status (folder_id, indexed_count, total_count, is_complete, last_indexed_at)
		VALUES (?, ?, ?, 1, CURRENT_TIMESTAMP)
		ON CONFLICT(folder_id) DO UPDATE SET
			indexed_count = excluded.indexed_count,
			total_count = excluded.total_count,
			is_complete = 1,
			last_indexed_at = excluded.last_indexed_at
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare FTS status update: %w", err)
	}
	defer stmt.Close()

	for _, fc := range counts {
		if _, err := stmt.ExecContext(ctx, fc.id, fc.count, fc.count); err != nil {
			return fmt.Errorf("failed to update FTS status for %s: %w", fc.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit FTS status update: %w", err)
	}
	for _, fc := range counts {
		if f.onComplete != nil {
			f.onComplete(fc.id)
		}
	}
	return nil
}

// IndexFolder indexes all messages in a folder
// This is idempotent - it will skip already indexed messages
func (f *FTSIndexer) IndexFolder(ctx context.Context, folderID string) error {
	f.mu.Lock()
	if f.indexing[folderID] {
		f.mu.Unlock()
		return nil // Already indexing this folder
	}
	f.indexing[folderID] = true
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		delete(f.indexing, folderID)
		f.mu.Unlock()
	}()

	// Check if folder is already fully indexed
	status, err := f.GetIndexStatus(folderID)
	if err != nil {
		return fmt.Errorf("failed to get index status: %w", err)
	}

	if status != nil && status.IsComplete {
		// Check if message count has changed
		var currentCount int
		err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE folder_id = ?`, folderID).Scan(&currentCount)
		if err != nil {
			return fmt.Errorf("failed to count messages: %w", err)
		}

		if currentCount == status.TotalCount {
			logging.Debug().Str("folderID", folderID).Msg("Folder already fully indexed")
			return nil
		}

		// Message count changed, need to re-index
		logging.Info().Str("folderID", folderID).
			Int("previousCount", status.TotalCount).
			Int("currentCount", currentCount).
			Msg("Message count changed, re-indexing folder")
	}

	// Get total message count for this folder
	var totalCount int
	err = f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE folder_id = ?`, folderID).Scan(&totalCount)
	if err != nil {
		return fmt.Errorf("failed to count messages: %w", err)
	}

	if totalCount == 0 {
		// Mark as complete even if empty
		if err := f.updateIndexStatus(ctx, folderID, 0, 0, true); err != nil {
			logging.Warn().Err(err).Str("folderID", folderID).Msg("Failed to update index status")
		}
		return nil
	}

	logging.Info().Str("folderID", folderID).Int("totalCount", totalCount).Msg("Starting FTS indexing for folder")

	// Initialize status
	if err := f.updateIndexStatus(ctx, folderID, 0, totalCount, false); err != nil {
		logging.Warn().Err(err).Str("folderID", folderID).Msg("Failed to initialize index status")
	}

	// Index in keyset batches (closing rows BEFORE opening write tx to prevent pool contention)
	const batchSize = 200
	indexed := 0
	var lastRowID int64

	type ftsBatchRow struct {
		rowid     int64
		subject   string
		fromName  string
		fromEmail string
		toList    string
		ccList    string
		snippet   string
		bodyText  string
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		rows, err := f.db.QueryContext(ctx, `
			SELECT m.rowid, m.subject, m.from_name, m.from_email, m.to_list, m.cc_list, m.snippet, m.body_text
			FROM messages m
			WHERE m.folder_id = ? AND m.rowid > ?
			ORDER BY m.rowid
			LIMIT ?
		`, folderID, lastRowID, batchSize)
		if err != nil {
			return fmt.Errorf("failed to get messages for indexing: %w", err)
		}

		batch := make([]ftsBatchRow, 0, batchSize)
		for rows.Next() {
			var rowid int64
			var subject, fromName, fromEmail, toList, ccList, snippet, bodyText sql.NullString

			if err := rows.Scan(&rowid, &subject, &fromName, &fromEmail, &toList, &ccList, &snippet, &bodyText); err != nil {
				rows.Close()
				return fmt.Errorf("failed to scan message: %w", err)
			}
			batch = append(batch, ftsBatchRow{
				rowid:     rowid,
				subject:   subject.String,
				fromName:  fromName.String,
				fromEmail: fromEmail.String,
				toList:    toList.String,
				ccList:    ccList.String,
				snippet:   snippet.String,
				bodyText:  bodyText.String,
			})
			lastRowID = rowid
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("failed to iterate messages for indexing: %w", err)
		}
		rows.Close()

		if len(batch) == 0 {
			break
		}

		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("failed to begin transaction: %w", err)
		}

		for _, r := range batch {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages_fts(messages_fts, rowid, subject, from_name, from_email, to_list, cc_list, snippet, body_text)
				SELECT 'delete', ?, ?, ?, ?, ?, ?, ?, ?
				WHERE EXISTS (SELECT 1 FROM messages_fts WHERE rowid = ?)
			`, r.rowid, r.subject, r.fromName, r.fromEmail, r.toList, r.ccList, r.snippet, r.bodyText, r.rowid); err != nil {
				logging.Debug().Err(err).Int64("rowid", r.rowid).Msg("FTS pre-delete failed (row may not exist)")
			}

			_, err = tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO messages_fts(rowid, subject, from_name, from_email, to_list, cc_list, snippet, body_text)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, r.rowid, r.subject, r.fromName, r.fromEmail, r.toList, r.ccList, r.snippet, r.bodyText)
			if err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("failed to insert into FTS: %w", err)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("failed to commit FTS batch: %w", err)
		}

		indexed += len(batch)

		// Update progress
		if err := f.updateIndexStatus(ctx, folderID, indexed, totalCount, false); err != nil {
			logging.Warn().Err(err).Str("folderID", folderID).Msg("Failed to update index status")
		}

		if f.onProgress != nil {
			f.onProgress(folderID, indexed, totalCount)
		}

		logging.Debug().
			Str("folderID", folderID).
			Int("indexed", indexed).
			Int("total", totalCount).
			Msg("FTS indexing progress")

		if len(batch) < batchSize {
			break
		}
		// Small delay to avoid blocking other operations
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Mark as complete
	if err := f.updateIndexStatus(ctx, folderID, indexed, totalCount, true); err != nil {
		logging.Warn().Err(err).Str("folderID", folderID).Msg("Failed to mark index as complete")
	}

	if f.onComplete != nil {
		f.onComplete(folderID)
	}

	logging.Info().Str("folderID", folderID).Int("indexed", indexed).Msg("FTS indexing completed for folder")
	return nil
}

// GetIndexStatus returns the indexing status for a folder
func (f *FTSIndexer) GetIndexStatus(folderID string) (*FTSIndexStatus, error) {
	var status FTSIndexStatus
	var lastIndexedAt sql.NullString

	err := f.db.QueryRow(`
		SELECT folder_id, indexed_count, total_count, is_complete, last_indexed_at
		FROM fts_index_status
		WHERE folder_id = ?
	`, folderID).Scan(&status.FolderID, &status.IndexedCount, &status.TotalCount, &status.IsComplete, &lastIndexedAt)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get index status: %w", err)
	}

	if lastIndexedAt.Valid {
		status.LastIndexedAt = lastIndexedAt.String
	}

	return &status, nil
}

// GetAllIndexStatuses returns indexing status for all folders
func (f *FTSIndexer) GetAllIndexStatuses() (map[string]*FTSIndexStatus, error) {
	rows, err := f.db.Query(`
		SELECT folder_id, indexed_count, total_count, is_complete, last_indexed_at
		FROM fts_index_status
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to get index statuses: %w", err)
	}
	defer rows.Close()

	statuses := make(map[string]*FTSIndexStatus)
	for rows.Next() {
		var status FTSIndexStatus
		var lastIndexedAt sql.NullString

		if err := rows.Scan(&status.FolderID, &status.IndexedCount, &status.TotalCount, &status.IsComplete, &lastIndexedAt); err != nil {
			return nil, fmt.Errorf("failed to scan index status: %w", err)
		}

		if lastIndexedAt.Valid {
			status.LastIndexedAt = lastIndexedAt.String
		}

		statuses[status.FolderID] = &status
	}

	return statuses, rows.Err()
}

// IsIndexComplete checks if a folder is fully indexed
func (f *FTSIndexer) IsIndexComplete(folderID string) bool {
	status, err := f.GetIndexStatus(folderID)
	if err != nil || status == nil {
		return false
	}
	return status.IsComplete
}

// IsAnyIndexing returns true if any folder is currently being indexed
func (f *FTSIndexer) IsAnyIndexing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.indexing) > 0
}

// GetIndexingFolders returns the list of folders currently being indexed
func (f *FTSIndexer) GetIndexingFolders() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	folders := make([]string, 0, len(f.indexing))
	for folderID := range f.indexing {
		folders = append(folders, folderID)
	}
	return folders
}

// updateIndexStatus updates the indexing status in the database
func (f *FTSIndexer) updateIndexStatus(ctx context.Context, folderID string, indexed, total int, complete bool) error {
	_, err := f.db.ExecContext(ctx, `
		INSERT INTO fts_index_status (folder_id, indexed_count, total_count, is_complete, last_indexed_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(folder_id) DO UPDATE SET
			indexed_count = excluded.indexed_count,
			total_count = excluded.total_count,
			is_complete = excluded.is_complete,
			last_indexed_at = excluded.last_indexed_at
	`, folderID, indexed, total, complete)
	return err
}

// RebuildIndex forces a complete rebuild of the FTS index for a folder
func (f *FTSIndexer) RebuildIndex(ctx context.Context, folderID string) error {
	logging.Info().Str("folderID", folderID).Msg("Rebuilding FTS index for folder")

	// Clear existing index status to force re-index
	_, err := f.db.ExecContext(ctx, `DELETE FROM fts_index_status WHERE folder_id = ?`, folderID)
	if err != nil {
		return fmt.Errorf("failed to clear index status: %w", err)
	}

	// Re-index the folder
	return f.IndexFolder(ctx, folderID)
}

// RebuildAllIndexes forces a complete rebuild of all FTS indexes
func (f *FTSIndexer) RebuildAllIndexes(ctx context.Context) error {
	logging.Info().Msg("Rebuilding all FTS indexes")

	// Clear all index statuses
	_, err := f.db.ExecContext(ctx, `DELETE FROM fts_index_status`)
	if err != nil {
		return fmt.Errorf("failed to clear all index statuses: %w", err)
	}

	if _, err := f.db.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("failed to rebuild FTS index: %w", err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('optimize')`); err != nil {
		logging.Warn().Err(err).Msg("Failed to optimize FTS index after rebuild")
	}

	return f.syncFolderIndexStatuses(ctx)
}
