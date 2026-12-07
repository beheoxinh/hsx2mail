package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	imapPkg "github.com/beheoxinh/hsx2mail/internal/imap"
	"github.com/beheoxinh/hsx2mail/internal/message"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// SyncMessages synchronizes messages for a folder with incremental sync support.
// syncPeriodDays determines how far back to sync (0 = all messages).
// Messages are fetched in two phases: headers first (fast), then bodies (background).
//
// NOTE: From the app package, prefer App.SyncFolder() over calling this directly.
// SyncFolder wraps SyncMessages with debouncing, cancellation of concurrent syncs
// on the same folder, and proper event emission (sync:progress, folder:synced).
// Calling SyncMessages directly from app/ risks race conditions when multiple
// operations trigger syncs on the same folder concurrently.
// preferIncremental routes flag reconciliation down the fast CONDSTORE
// CHANGEDSINCE path (skipping the O(window) full re-fetch). Set true only for the
// IDLE-triggered inbox sync (new-mail + cross-client deletions), which needs to be
// light; the scheduled sync passes false so it stays the authoritative full
// reconciliation. Deletion detection (the UID diff below) is unaffected either way.
func (e *Engine) SyncMessages(ctx context.Context, accountID, folderID string, syncPeriodDays int, preferIncremental bool) error {
	// Check context at start
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Get folder from store
	f, err := e.folderStore.Get(folderID)
	if err != nil {
		return fmt.Errorf("failed to get folder: %w", err)
	}
	if f == nil {
		return fmt.Errorf("folder not found: %s", folderID)
	}

	e.log.Debug().
		Str("account", accountID).
		Str("folder", f.Path).
		Int("syncPeriodDays", syncPeriodDays).
		Msg("Syncing messages (incremental)")

	// Get a connection from the pool
	conn, err := e.pool.GetConnection(ctx, accountID)
	if err != nil {
		return fmt.Errorf("failed to get connection: %w", err)
	}
	// Use closure so defer releases (or discards on cancellation) the current conn,
	// which may be reassigned during connection recovery or nil if recovery failed.
	defer func() {
		if conn == nil {
			return
		}
		if ctx.Err() != nil {
			e.pool.Discard(conn)
		} else {
			e.pool.Release(conn)
		}
	}()

	// Server-authoritative unseen count. Issue STATUS on this connection BEFORE
	// selecting the mailbox — STATUS on the currently-selected mailbox is
	// RFC 3501 §6.3.10-undefined and some servers return bogus values there (the
	// sidebar "random big number"). We do NOT grab a second pooled connection
	// here: doing so under a bounded pool can deadlock concurrent folder syncs.
	// The value is also sanity-checked below (unseen can never exceed total).
	mailboxStatus, statusErr := conn.Client().GetMailboxStatus(ctx, f.Path)
	if statusErr != nil {
		e.log.Warn().Err(statusErr).Str("folder", f.Path).Msg("Failed to get mailbox status for unseen count")
		mailboxStatus = nil
	}

	// Select the mailbox
	mailbox, err := conn.Client().SelectMailbox(ctx, f.Path)
	if err != nil {
		return fmt.Errorf("failed to select mailbox: %w", err)
	}

	// CONDSTORE baseline for this cycle's flag-sync decision. Captured BEFORE
	// any mutation of f, so a UIDValidity reset below clears it explicitly.
	// See condstore.go (shouldUseCondStore / nextModSeq).
	prevModSeq := f.HighestModSeq
	uidValidityChanged := false

	// Check for UIDValidity change (mailbox recreated)
	if f.UIDValidity != 0 && f.UIDValidity != mailbox.UIDValidity {
		e.log.Warn().
			Str("folder", f.Path).
			Uint32("old", f.UIDValidity).
			Uint32("new", mailbox.UIDValidity).
			Msg("UIDValidity changed, full resync required")

		// Delete all local messages and record the new UIDValidity in one
		// transaction, so a crash can never leave the folder looking like it
		// still needs a resync (which would repeat this full refetch forever).
		if err := e.messageStore.ResetForUIDValidityChange(folderID, mailbox.UIDValidity); err != nil {
			return fmt.Errorf("failed to reset folder for full resync: %w", err)
		}
		f.UIDValidity = mailbox.UIDValidity
		// The old modseq refers to a different universe of UIDs after a
		// mailbox recreation; treat this cycle as first-sync.
		uidValidityChanged = true
		prevModSeq = 0
	}

	// Calculate sync date cutoff
	var sinceDate time.Time
	if syncPeriodDays > 0 {
		sinceDate = time.Now().AddDate(0, 0, -syncPeriodDays)
		e.log.Debug().
			Time("sinceDate", sinceDate).
			Int("syncPeriodDays", syncPeriodDays).
			Msg("Using date-based sync filter")

		// IMAP SINCE compares calendar dates (ignoring time-of-day) against
		// INTERNALDATE, whereas DeleteOlderThanInFolder compares against the Date
		// header. Leave a 1-day calendar buffer on local pruning so boundary-day
		// or timezone-skewed messages are not deleted and re-fetched every cycle.
		pruneCutoff := sinceDate.UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
		deleted, err := e.messageStore.DeleteOlderThanInFolder(accountID, folderID, pruneCutoff)
		if err != nil {
			e.log.Warn().Err(err).Msg("Failed to delete old messages")
		} else if deleted > 0 {
			e.log.Info().Int("deleted", deleted).Msg("Deleted messages older than sync period")
		}
	}

	// Get local message UIDs.
	//
	// Both UID lists are kept as sorted slices and probed with a binary
	// search instead of materialised into map[uint32]bool. A 100k-message
	// folder used to allocate two hash tables on every sync cycle -- the
	// memory and the GC pressure scaled with total mail even though the
	// comparison itself is a sorted merge. The merge below is a single O(n+m)
	// pass with no per-row allocation.
	localUIDs, err := e.messageStore.GetAllUIDs(folderID)
	if err != nil {
		return fmt.Errorf("failed to get local UIDs: %w", err)
	}
	sort.Slice(localUIDs, func(i, j int) bool { return localUIDs[i] < localUIDs[j] })

	// Check context before fetching UIDs
	if ctx.Err() != nil {
		e.log.Debug().Msg("Header sync cancelled before fetching UIDs")
		return ctx.Err()
	}

	// Emit "messages" phase - fetching message list from server (UID SEARCH)
	e.emitProgress(accountID, folderID, 0, 0, "messages")

	// Fetch UIDs from server (filtered by date if syncPeriodDays > 0)
	var remoteUIDs []uint32
	if syncPeriodDays > 0 {
		remoteUIDs, err = e.fetchUIDsSince(ctx, conn.Client().RawClient(), sinceDate)
	} else {
		remoteUIDs, err = e.fetchAllUIDs(ctx, conn.Client().RawClient())
	}
	if err != nil {
		e.log.Error().Err(err).Str("folder", f.Path).Msg("Failed to fetch UIDs from server - aborting sync to prevent data loss")
		return fmt.Errorf("failed to fetch UIDs: %w", err)
	}

	e.log.Debug().
		Str("folder", f.Path).
		Int("localCount", len(localUIDs)).
		Int("remoteCount", len(remoteUIDs)).
		Msg("UID comparison")

	// SAFEGUARD: If remote returns empty but we have local messages, something is wrong
	// This could be a network issue, server error, or connection problem
	// Do NOT delete local messages in this case (unless we're using date filtering)
	if len(remoteUIDs) == 0 && len(localUIDs) > 0 && syncPeriodDays == 0 {
		e.log.Warn().
			Str("folder", f.Path).
			Int("localCount", len(localUIDs)).
			Msg("Server returned 0 messages but we have local messages - skipping deletion to prevent data loss")
		// Still try to update folder metadata but don't delete anything
		now := time.Now()
		f.LastSync = &now
		if err := e.folderStore.Update(f); err != nil {
			e.log.Warn().Err(err).Msg("Failed to update folder sync state")
		}
		return nil
	}

	// IMAP servers return SEARCH results in ascending UID order, but a
	// client is not required to rely on that, so sort defensively. The
	// server list is already sorted in practice, so this is a no-op scan.
	sort.Slice(remoteUIDs, func(i, j int) bool { return remoteUIDs[i] < remoteUIDs[j] })

	// One ordered pass over both sorted lists yields all three sets.
	newUIDs, deletedUIDs, existingUIDs := diffUIDs(localUIDs, remoteUIDs)

	// SAFEGUARD: Warn if we're about to delete a large percentage of messages
	// This could indicate a problem with the sync rather than actual deletions
	if len(localUIDs) > 10 && len(deletedUIDs) > len(localUIDs)/2 && syncPeriodDays == 0 {
		e.log.Warn().
			Str("folder", f.Path).
			Int("localCount", len(localUIDs)).
			Int("deletedCount", len(deletedUIDs)).
			Msg("About to delete more than 50% of local messages - this may indicate a sync issue")
	}

	// Check if this is a Gmail account — messages hidden by Trash/Spam label
	// still exist but are invisible in other IMAP mailbox views.
	isGmail := false
	if acc, accErr := e.accountStore.Get(accountID); accErr == nil && acc != nil {
		isGmail = acc.IMAPHost == "imap.gmail.com"
	}

	// Delete removed messages
	//
	// Gmail hides a message from every other IMAP view once a Trash or Spam
	// label is added, so the UID disappears from this folder's server listing
	// even though the message isn't truly deleted. Resolve that for the whole
	// batch up front — the old loop ran GetByUID + 2x ExistsInFolder per uid
	// (3N queries) with the IMAP connection held for the duration.
	hiddenByLabel := map[uint32]bool{}
	if isGmail && len(deletedUIDs) > 0 {
		info, infoErr := e.messageStore.GetDeletedUIDInfo(folderID, accountID, deletedUIDs)
		if infoErr != nil {
			// Without the label check we would delete live messages, so
			// skip the whole batch rather than guess.
			e.log.Warn().Err(infoErr).Msg("Failed to resolve Gmail Trash/Spam copies - skipping local deletes")
		} else {
			for uid, i := range info {
				if len(i.SpecialFolderTypes) > 0 {
					hiddenByLabel[uid] = true
					e.log.Debug().Uint32("uid", uid).Str("messageID", i.MessageID).
						Strs("folderTypes", i.SpecialFolderTypes).
						Msg("Gmail: skipping local delete - message hidden by Trash/Spam label")
				}
			}
		}
	}

	if len(deletedUIDs) > 0 {
		uidsToDelete := make([]uint32, 0, len(deletedUIDs))
		for _, uid := range deletedUIDs {
			if !hiddenByLabel[uid] {
				uidsToDelete = append(uidsToDelete, uid)
			}
		}
		if len(uidsToDelete) > 0 {
			if err := e.messageStore.DeleteByUIDs(folderID, uidsToDelete); err != nil {
				e.log.Warn().Err(err).Int("count", len(uidsToDelete)).Msg("Failed to batch delete vanished messages")
			}
		}
	}

	// Sync flags for existing messages (messages that exist both locally and on server)
	// flagSyncOK gates whether the persisted HighestModSeq is allowed to
	// advance below. Stays true on success; flipped to false if the only
	// available flag-sync path failed. See nextModSeq in condstore.go.
	flagSyncOK := true
	if len(existingUIDs) > 0 {
		flagSyncOK = e.runFlagSync(
			ctx,
			conn.Client().RawClient(),
			folderID,
			existingUIDs,
			uidValidityChanged,
			prevModSeq,
			mailbox.HighestModSeq,
			conn.Client().SupportsCondStore(),
			preferIncremental,
		)
	}

	// Fetch new messages with incremental approach (headers first)
	if len(newUIDs) > 0 {
		// Sort UIDs descending (newest first)
		sort.Slice(newUIDs, func(i, j int) bool {
			return newUIDs[i] > newUIDs[j]
		})

		e.log.Info().
			Int("count", len(newUIDs)).
			Msg("Fetching new messages (headers first)")

		// Track connection recovery attempts for header sync
		headerConnectionFailures := 0

		// Fetch headers in batches
		for i := 0; i < len(newUIDs); i += headerBatchSize {
			// Check context at start of each batch
			if ctx.Err() != nil {
				e.log.Debug().Msg("Header sync cancelled")
				return ctx.Err()
			}

			end := i + headerBatchSize
			if end > len(newUIDs) {
				end = len(newUIDs)
			}
			batch := newUIDs[i:end]

			// Emit progress
			e.emitProgress(accountID, folderID, i, len(newUIDs), "headers")

			// Fetch headers for this batch with retry on connection error
			batchRetries := 0
			for {
				err := e.fetchMessageHeaders(ctx, conn.Client().RawClient(), accountID, folderID, batch)
				if err == nil {
					break // Success
				}

				// Check if this was a cancellation
				if ctx.Err() != nil {
					e.log.Debug().Msg("Header sync cancelled during batch fetch")
					return ctx.Err()
				}

				// Check if this is a connection error
				if imapPkg.IsConnectionError(err) {
					headerConnectionFailures++
					batchRetries++

					// Check if we've exhausted connection recovery attempts
					if headerConnectionFailures > maxConnectionRetries {
						e.log.Error().
							Int("connectionFailures", headerConnectionFailures).
							Msg("Header sync aborted - connection recovery failed")
						return fmt.Errorf("header sync connection recovery failed after %d attempts", headerConnectionFailures)
					}

					e.log.Debug().
						Err(err).
						Int("attempt", headerConnectionFailures).
						Int("batchRetry", batchRetries).
						Msg("Connection error during header fetch, attempting recovery")

					// Discard dead connection and get a new one
					e.pool.Discard(conn)

					conn, err = e.pool.GetConnection(ctx, accountID)
					if err != nil {
						return fmt.Errorf("failed to get new connection during header sync: %w", err)
					}

					// Re-select mailbox on new connection (defer handles Release/Discard)
					_, err = conn.Client().SelectMailbox(ctx, f.Path)
					if err != nil {
						return fmt.Errorf("failed to select mailbox on new connection: %w", err)
					}

					e.log.Debug().Msg("Connection recovered for header sync")
					// Retry this batch with the new connection
					continue
				}

				// Non-connection error - log and continue to next batch
				e.log.Warn().Err(err).Int("batch", i/headerBatchSize).Msg("Failed to fetch header batch")
				break
			}
		}

		// Emit final progress for headers
		e.emitProgress(accountID, folderID, len(newUIDs), len(newUIDs), "headers")
	} else {
		// No new messages - emit 1/1 so frontend shows 100% complete, not 0%
		// (0/0 would result in 0% which looks like it's stuck)
		e.emitProgress(accountID, folderID, 1, 1, "headers")
	}

	// Update sync state
	now := time.Now()
	f.UIDValidity = mailbox.UIDValidity
	f.UIDNext = mailbox.UIDNext
	// Pin modseq when flag sync didn't fully succeed — advancing the
	// baseline after a partial failure silently skips whatever the failed
	// cycle missed. See nextModSeq in condstore.go.
	f.HighestModSeq = nextModSeq(flagSyncOK, mailbox.HighestModSeq, prevModSeq)
	f.TotalCount = int(mailbox.Messages)
	f.LastSync = &now

	// Prefer the server's authoritative unread count, but only when it's
	// plausible — unseen can never exceed the total message count. A bogus value
	// (the sidebar "random big number", from an undefined STATUS on a selected
	// mailbox) or a missing STATUS falls back to the local unread count.
	serverUnseenOK := mailboxStatus != nil && int(mailboxStatus.Unseen) <= f.TotalCount
	if serverUnseenOK {
		f.UnreadCount = int(mailboxStatus.Unseen)
	}
	if !serverUnseenOK {
		if localCount, cErr := e.messageStore.CountUnreadByFolder(folderID); cErr == nil {
			f.UnreadCount = localCount
		}
	}

	if err := e.folderStore.Update(f); err != nil {
		e.log.Warn().Err(err).Msg("Failed to update folder sync state")
	}

	e.log.Info().
		Str("folder", f.Path).
		Int("new", len(newUIDs)).
		Int("deleted", len(deletedUIDs)).
		Msg("Message sync complete (headers)")

	return nil
}

// SyncFolderFlags does a lightweight, flags-only reconciliation of a folder for
// the IDLE fast path. It reconciles flag changes (CONDSTORE incremental when the
// server supports it, else a full flag fetch) and refreshes the unread count —
// WITHOUT the remote UID search / new-mail / header fetch that SyncMessages does.
// This keeps a cross-client read/unread change near-instant. The scheduled
// SyncMessages remains the authoritative full reconciliation, and is the only
// path that detects server-side deletions — so this method deliberately skips
// them (an IDLE FETCH never implies a deletion).
//
// Returns nil (no-op) on a UIDValidity reset: the scheduled full sync owns
// mailbox-recreation handling.
func (e *Engine) SyncFolderFlags(ctx context.Context, accountID, folderID string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	f, err := e.folderStore.Get(folderID)
	if err != nil {
		return fmt.Errorf("failed to get folder: %w", err)
	}
	if f == nil {
		return fmt.Errorf("folder not found: %s", folderID)
	}

	conn, err := e.pool.GetConnection(ctx, accountID)
	if err != nil {
		return fmt.Errorf("failed to get connection: %w", err)
	}
	defer func() { e.pool.Release(conn) }()

	// Server-authoritative unseen count — STATUS before SELECT, same rationale as
	// SyncMessages (STATUS on the selected mailbox is RFC 3501 §6.3.10-undefined).
	mailboxStatus, statusErr := conn.Client().GetMailboxStatus(ctx, f.Path)
	if statusErr != nil {
		e.log.Warn().Err(statusErr).Str("folder", f.Path).Msg("Flag-only sync: failed to get mailbox status")
		mailboxStatus = nil
	}

	mailbox, err := conn.Client().SelectMailbox(ctx, f.Path)
	if err != nil {
		return fmt.Errorf("failed to select mailbox: %w", err)
	}

	// UIDValidity reset ⇒ mailbox recreated. Defer to the scheduled full sync
	// rather than reconcile flags against a stale UID universe.
	if f.UIDValidity != 0 && f.UIDValidity != mailbox.UIDValidity {
		e.log.Info().Str("folder", f.Path).Msg("Flag-only sync: UIDValidity changed, deferring to full sync")
		return nil
	}

	// Brief progress so the sync stays visible and the indicator clears cleanly.
	e.emitProgress(accountID, folderID, 0, 0, "messages")

	localUIDs, err := e.messageStore.GetAllUIDs(folderID)
	if err != nil {
		return fmt.Errorf("failed to get local UIDs: %w", err)
	}

	prevModSeq := f.HighestModSeq
	flagSyncOK := true
	if len(localUIDs) > 0 {
		flagSyncOK = e.runFlagSync(
			ctx,
			conn.Client().RawClient(),
			folderID,
			localUIDs,
			false, // uidValidityChanged: handled above
			prevModSeq,
			mailbox.HighestModSeq,
			conn.Client().SupportsCondStore(),
			true, // preferIncremental: IDLE fast path
		)
	}

	// Advance the persisted modseq only when the flag sync succeeded.
	f.HighestModSeq = nextModSeq(flagSyncOK, mailbox.HighestModSeq, prevModSeq)

	// Prefer the server's unseen count when plausible (unseen ≤ total), else the
	// local count — same sanity guard as SyncMessages against a bogus STATUS.
	serverUnseenOK := mailboxStatus != nil && int(mailboxStatus.Unseen) <= f.TotalCount
	if serverUnseenOK {
		f.UnreadCount = int(mailboxStatus.Unseen)
	}
	if !serverUnseenOK {
		if localCount, cErr := e.messageStore.CountUnreadByFolder(folderID); cErr == nil {
			f.UnreadCount = localCount
		}
	}

	if err := e.folderStore.Update(f); err != nil {
		return fmt.Errorf("failed to update folder: %w", err)
	}

	e.emitProgress(accountID, folderID, 1, 1, "headers")
	return nil
}

// syncMessageFlags fetches and updates flags for existing messages from the IMAP server.
// This ensures local message flags stay in sync with server changes (e.g., webmail).
// flagsChanged reports whether the server's flags differ from what we have
// stored. A UID absent from local yields the zero FlagUpdate, so a message we
// have never written always counts as changed and gets persisted; an existing
// row counts as unchanged only when every flag matches.
func flagsChanged(local message.FlagUpdate, isRead, isStarred, isAnswered, isForwarded, isDraft, isDeleted bool) bool {
	return local.IsRead != isRead ||
		local.IsStarred != isStarred ||
		local.IsAnswered != isAnswered ||
		local.IsForwarded != isForwarded ||
		local.IsDraft != isDraft ||
		local.IsDeleted != isDeleted
}

func (e *Engine) syncMessageFlags(ctx context.Context, client *imapclient.Client, folderID string, uids []uint32) error {
	if len(uids) == 0 {
		return nil
	}

	// Snapshot the flags we already hold so the reconcile below only writes rows
	// that actually differ. Full reconciliation is the authoritative path and runs
	// on every manual and auto folder sync, so on a quiet mailbox this is the
	// difference between rewriting every row in the folder and writing the handful
	// that changed. Comparing against what is really stored (rather than a cached
	// assumption) is what keeps the periodic full sweep self-healing.
	localFlags, err := e.messageStore.GetUIDFlags(folderID)
	if err != nil {
		return fmt.Errorf("failed to load local flags: %w", err)
	}

	// Fetch flags in batches to avoid overwhelming the server
	const flagBatchSize = 500
	for i := 0; i < len(uids); i += flagBatchSize {
		// Check for cancellation
		if ctx.Err() != nil {
			return ctx.Err()
		}

		end := i + flagBatchSize
		if end > len(uids) {
			end = len(uids)
		}
		batch := uids[i:end]

		// Convert to imap.UIDSet
		uidSet := imap.UIDSet{}
		for _, uid := range batch {
			uidSet.AddNum(imap.UID(uid))
		}

		// Fetch flags for these UIDs. UID:true is explicit (belt-and-suspenders;
		// a UID FETCH returns UID implicitly per RFC, but some servers/libs are
		// happier when it's requested).
		fetchOptions := &imap.FetchOptions{
			UID:   true,
			Flags: true,
		}

		fetchCmd := client.Fetch(uidSet, fetchOptions)

		// Collect all flag updates for batch DB update
		var flagUpdates []message.FlagUpdate

		for {
			msg := fetchCmd.Next()
			if msg == nil {
				break
			}

			// Collect the fetch data
			var fetchedUID uint32
			var isRead, isStarred, isAnswered, isForwarded, isDraft, isDeleted bool

			for {
				item := msg.Next()
				if item == nil {
					break
				}

				switch data := item.(type) {
				case imapclient.FetchItemDataUID:
					fetchedUID = uint32(data.UID)
				case imapclient.FetchItemDataFlags:
					for _, flag := range data.Flags {
						switch flag {
						case imap.FlagSeen:
							isRead = true
						case imap.FlagFlagged:
							isStarred = true
						case imap.FlagAnswered:
							isAnswered = true
						case imap.FlagDraft:
							isDraft = true
						case imap.FlagDeleted:
							isDeleted = true
						case "$Forwarded", "\\Forwarded":
							isForwarded = true
						}
					}
				}
			}

			// Collect flag update for batch processing, but only when it would
			// actually change the row. Skipping the no-op is the whole point:
			// a message nobody touched must not cost a row write.
			if fetchedUID > 0 && flagsChanged(localFlags[fetchedUID], isRead, isStarred, isAnswered, isForwarded, isDraft, isDeleted) {
				flagUpdates = append(flagUpdates, message.FlagUpdate{
					UID:         fetchedUID,
					IsRead:      isRead,
					IsStarred:   isStarred,
					IsAnswered:  isAnswered,
					IsForwarded: isForwarded,
					IsDraft:     isDraft,
					IsDeleted:   isDeleted,
				})
			}
		}

		if err := fetchCmd.Close(); err != nil {
			return fmt.Errorf("failed to fetch flags: %w", err)
		}

		// Batch update all flags in a single transaction
		if len(flagUpdates) > 0 {
			if err := e.messageStore.UpdateFlagsByUIDBatch(folderID, flagUpdates); err != nil {
				e.log.Warn().Err(err).Int("count", len(flagUpdates)).Msg("Failed to batch update message flags")
			}
		}
	}

	e.log.Debug().Int("count", len(uids)).Msg("Synced message flags")
	return nil
}

// fetchUIDsSince fetches UIDs of messages since the given date.
// Uses a goroutine to allow context cancellation since Wait() blocks indefinitely.
func (e *Engine) fetchUIDsSince(ctx context.Context, client *imapclient.Client, since time.Time) ([]uint32, error) {
	e.log.Debug().Time("since", since).Msg("Fetching UIDs since date")

	// UID Search for messages since the given date
	searchCmd := client.UIDSearch(&imap.SearchCriteria{
		Since:   since,
		NotFlag: []imap.Flag{imap.FlagDeleted},
	}, nil)

	// Run Wait() in a goroutine to allow context cancellation
	type searchResult struct {
		data *imap.SearchData
		err  error
	}
	resultCh := make(chan searchResult, 1)
	go func() {
		data, err := searchCmd.Wait()
		resultCh <- searchResult{data, err}
	}()

	// Wait for either result or context cancellation
	select {
	case <-ctx.Done():
		e.log.Debug().Msg("UID search (since) cancelled by context")
		return nil, ctx.Err()
	case result := <-resultCh:
		if result.err != nil {
			e.log.Error().Err(result.err).Msg("UID search (since) command failed")
			return nil, fmt.Errorf("UID search failed: %w", result.err)
		}

		var uids []uint32
		for _, uid := range result.data.AllUIDs() {
			uids = append(uids, uint32(uid))
		}

		e.log.Debug().Int("count", len(uids)).Msg("Fetched UIDs since date")
		return uids, nil
	}
}

// fetchAllUIDs fetches all UIDs from the currently selected mailbox.
// Uses a goroutine to allow context cancellation since Wait() blocks indefinitely.
func (e *Engine) fetchAllUIDs(ctx context.Context, client *imapclient.Client) ([]uint32, error) {
	e.log.Debug().Msg("Fetching all UIDs from server")

	// UID Search for all messages (must use UIDSearch to get UIDs, not sequence numbers)
	searchCmd := client.UIDSearch(&imap.SearchCriteria{
		NotFlag: []imap.Flag{imap.FlagDeleted},
	}, nil)

	// Run Wait() in a goroutine to allow context cancellation
	type searchResult struct {
		data *imap.SearchData
		err  error
	}
	resultCh := make(chan searchResult, 1)
	go func() {
		data, err := searchCmd.Wait()
		resultCh <- searchResult{data, err}
	}()

	// Wait for either result or context cancellation
	select {
	case <-ctx.Done():
		e.log.Debug().Msg("UID search cancelled by context")
		return nil, ctx.Err()
	case result := <-resultCh:
		if result.err != nil {
			e.log.Error().Err(result.err).Msg("UID search command failed")
			return nil, fmt.Errorf("UID search failed: %w", result.err)
		}

		var uids []uint32
		for _, uid := range result.data.AllUIDs() {
			uids = append(uids, uint32(uid))
		}

		return uids, nil
	}
}

// fetchMessageHeaders fetches only headers (envelope, flags) for the given UIDs.
// Messages are saved with BodyFetched=false, bodies to be fetched later.
func (e *Engine) fetchMessageHeaders(ctx context.Context, client *imapclient.Client, accountID, folderID string, uids []uint32) error {
	if len(uids) == 0 {
		return nil
	}

	e.log.Debug().Int("count", len(uids)).Msg("Fetching message headers")

	// Convert to imap.UIDSet
	uidSet := imap.UIDSet{}
	for _, uid := range uids {
		uidSet.AddNum(imap.UID(uid))
	}

	// Fetch only envelope, flags, size, internal date, and HEADER (not full body)
	fetchOptions := &imap.FetchOptions{
		Envelope:     true,
		Flags:        true,
		RFC822Size:   true,
		InternalDate: true,
		UID:          true,
		BodySection: []*imap.FetchItemBodySection{
			{
				Specifier: imap.PartSpecifierHeader, // Only headers, not body
				Peek:      true,
			},
		},
	}

	fetchCmd := client.Fetch(uidSet, fetchOptions)

	// Stream messages one at a time instead of blocking on Collect()
	// This allows cancellation between messages and prevents indefinite blocking
	var savedMessages []*message.Message
	fetchedCount := 0

	for {
		// Check for cancellation between messages
		if ctx.Err() != nil {
			fetchCmd.Close()
			e.log.Warn().
				Int("fetched", fetchedCount).
				Int("requested", len(uids)).
				Msg("Header fetch cancelled, saved partial results")
			// Don't return error - we saved what we got
			break
		}

		msg := fetchCmd.Next()
		if msg == nil {
			break
		}

		// Collect all data items for this message
		var fetchedUID imap.UID
		var envelope *imap.Envelope
		var flags []imap.Flag
		var rfc822Size int64
		var headerBytes []byte

		for {
			item := msg.Next()
			if item == nil {
				break
			}

			switch data := item.(type) {
			case imapclient.FetchItemDataUID:
				fetchedUID = data.UID
			case imapclient.FetchItemDataEnvelope:
				envelope = data.Envelope
			case imapclient.FetchItemDataFlags:
				flags = data.Flags
			case imapclient.FetchItemDataRFC822Size:
				rfc822Size = data.Size
			case imapclient.FetchItemDataBodySection:
				// Read header bytes from literal reader
				if data.Literal != nil {
					var err error
					headerBytes, err = io.ReadAll(data.Literal)
					if err != nil {
						e.log.Warn().Err(err).Uint32("uid", uint32(fetchedUID)).Msg("Failed to read header literal")
					}
				}
			}
		}

		if fetchedUID == 0 {
			e.log.Warn().Msg("Received message without UID in header fetch")
			continue
		}

		// Build message from streamed data
		m := &message.Message{
			AccountID:   accountID,
			FolderID:    folderID,
			UID:         uint32(fetchedUID),
			ReceivedAt:  time.Now().UTC(),
			BodyFetched: false, // Headers only, no body yet
			Size:        int(rfc822Size),
		}

		// Parse envelope using shared helper
		applyEnvelopeToMessage(m, envelope)

		// Extract References and read receipt header in a single pass
		var references []string
		if len(headerBytes) > 0 {
			references, m.ReadReceiptTo = e.extractHeaderFields(headerBytes)
		}

		// Store references as JSON array
		if len(references) > 0 {
			refsJSON, _ := json.Marshal(references)
			m.References = string(refsJSON)
		}

		// Parse flags using shared helper
		applyFlagsToMessage(m, flags)

		// Queue for a single batched write after the stream closes. Writing
		// per message cost one WAL commit each; a 500-message folder refresh
		// meant 500 commits contending with the FTS triggers and the pool.
		savedMessages = append(savedMessages, m)
		fetchedCount++
	}

	// One transaction for the whole header batch. On failure fall back to the
	// original per-message path so a single bad row still cannot block the
	// rest of the batch.
	if err := e.messageStore.UpsertBatch(savedMessages); err != nil {
		e.log.Warn().Err(err).Int("count", len(savedMessages)).
			Msg("Batched header upsert failed, retrying one at a time")
		for _, m := range savedMessages {
			if upsertErr := e.messageStore.Upsert(m); upsertErr != nil {
				e.log.Warn().Err(upsertErr).Uint32("uid", m.UID).Msg("Failed to save message header")
			}
		}
	}

	if err := fetchCmd.Close(); err != nil {
		if ctx.Err() == nil && imapPkg.IsConnectionError(err) && fetchedCount == 0 {
			return err
		}
		e.log.Warn().Err(err).
			Int("fetched", fetchedCount).
			Int("requested", len(uids)).
			Msg("Header fetch close error, continuing with saved messages")

		// Recovery path for malformed-envelope servers (e.g., Mailfence emitting a bare
		// space where "" or NIL should be for an empty subject — see issue #209). Only
		// triggers on this specific parse error signature; everything else falls through
		// to the existing "log + continue with partial results" behavior.
		if strings.Contains(err.Error(), `expected string, got " "`) && fetchedCount < len(uids) {
			savedUIDs := make(map[uint32]bool, len(savedMessages))
			for _, m := range savedMessages {
				savedUIDs[m.UID] = true
			}
			missing := make([]uint32, 0, len(uids)-fetchedCount)
			for _, u := range uids {
				if !savedUIDs[u] {
					missing = append(missing, u)
				}
			}
			recovered, recErr := e.recoverFailedHeaderBatch(ctx, client, accountID, folderID, missing)
			if recErr != nil {
				e.log.Warn().Err(recErr).Msg("Header recovery returned error")
			}
			savedMessages = append(savedMessages, recovered...)
			fetchedCount += len(recovered)
		}
	}

	e.log.Debug().
		Int("fetched", fetchedCount).
		Int("requested", len(uids)).
		Msg("Header fetch complete")

	// Compute thread IDs after saving and reconcile related messages in a single transaction.
	threadIDs := e.computeThreadIDsBatch(accountID, savedMessages)
	if err := e.messageStore.UpdateThreadsAndReconcileBatch(accountID, savedMessages, threadIDs); err != nil {
		e.log.Warn().Err(err).Int("count", len(savedMessages)).Msg("Failed to batch update/reconcile threads")
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	return nil
}

// diffUIDs splits two ascending UID lists into new (remote only), deleted
// (local only) and existing (present in both).
//
// It replaced two map[uint32]bool built per sync: for a 100k-message folder
// those were the single largest allocations in the whole cycle, and the
// deletion-safety guards downstream only ever needed counts and membership.
// It also removes the non-determinism that came from ranging over a map, so
// the delete loop always runs in ascending UID order.
func diffUIDs(localUIDs, remoteUIDs []uint32) (newUIDs, deletedUIDs, existingUIDs []uint32) {
	i, j := 0, 0
	for i < len(localUIDs) && j < len(remoteUIDs) {
		switch {
		case localUIDs[i] < remoteUIDs[j]:
			deletedUIDs = append(deletedUIDs, localUIDs[i])
			i++
		case remoteUIDs[j] < localUIDs[i]:
			newUIDs = append(newUIDs, remoteUIDs[j])
			j++
		default:
			existingUIDs = append(existingUIDs, localUIDs[i])
			i++
			j++
		}
	}
	deletedUIDs = append(deletedUIDs, localUIDs[i:]...)
	newUIDs = append(newUIDs, remoteUIDs[j:]...)
	return newUIDs, deletedUIDs, existingUIDs
}

/*
// parseMessageHeaderBuffer parses an IMAP FetchMessageBuffer containing only headers.
//
// UNUSED: This function is not called anywhere. Header parsing is done inline in
// fetchMessageHeaders using streaming (Next() loop) instead of FetchMessageBuffer.
func (e *Engine) parseMessageHeaderBuffer(accountID, folderID string, buf *imapclient.FetchMessageBuffer) (*message.Message, error) {
	m := &message.Message{
		AccountID:   accountID,
		FolderID:    folderID,
		UID:         uint32(buf.UID),
		ReceivedAt:  time.Now().UTC(),
		BodyFetched: false, // Headers only, no body yet
	}

	// Parse envelope
	applyEnvelopeToMessage(m, buf.Envelope)

	// Extract References and read receipt header from headers
	var references []string
	for _, section := range buf.BodySection {
		if len(section.Bytes) > 0 {
			references = e.extractReferences(section.Bytes)
			m.ReadReceiptTo = e.extractDispositionNotificationTo(section.Bytes)

			// Check for attachments from Content-Type header
			// This is a heuristic - we'll confirm when fetching body
			headerStr := string(section.Bytes)
			if strings.Contains(strings.ToLower(headerStr), "multipart/mixed") ||
				strings.Contains(strings.ToLower(headerStr), "application/") {
				m.HasAttachments = true
			}
			break
		}
	}

	// Store references as JSON array
	if len(references) > 0 {
		refsJSON, _ := json.Marshal(references)
		m.References = string(refsJSON)
	}

	// Parse flags
	applyFlagsToMessage(m, buf.Flags)

	// Size
	m.Size = int(buf.RFC822Size)

	// No snippet yet - will be generated when body is fetched

	return m, nil
}
*/
