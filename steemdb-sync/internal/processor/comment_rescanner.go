package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/steemit/steemdb-sync/internal/config"
	"github.com/steemit/steemdb-sync/internal/rpc"
	protocolapi "github.com/steemit/steemutil/protocol/api"
	drivermongo "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// CommentRescanner periodically refreshes comment documents by calling get_content RPC.
// It fills dynamic fields (depth, active_votes, payouts, cashout_time, etc.) that the
// comment handler (Batch 2) cannot write from op data alone.
//
// Two queues (mirrors legacy sync.py update_queue):
//  1. Recent posts rescan: comments created within window_days whose `scanned`
//     is more than stale_hours old
//  2. Past-payout rescan: comments old enough that their payout has settled and
//     that carry no `payout_scanned_at` marker yet
//
// The payout queue is the only path that replaces a comment's pre-payout
// estimate with its final payout, so every reader of comment payout fields
// (the labs/clients reward column among them) depends on it having run: a
// comment that never enters it keeps the `pending_payout_value` captured a few
// hours after publication, forever.
//
// NOTE on `scanned`: it is written by the comment handler on every comment op
// (edits included) as well as by this rescanner, so it means "the document was
// last written" — it is the staleness cursor for queue 1, not a snapshot time.
// The rescanner additionally writes `rescanned_at`, which no other writer
// touches and which therefore means "this document's active_votes were
// refreshed at this instant". Readers stating the freshness of vote data (the
// web rshares board) must read `rescanned_at`.
//
// Uses a bounded worker pool (default 5) for concurrent get_content calls,
// since get_content is a single-item RPC (unlike get_accounts which is batched).
type CommentRescanner struct {
	cfg         *config.Config
	rpcClient   *rpc.Client
	commentCol  *drivermongo.Collection
	statusCol   *drivermongo.Collection

	interval    time.Duration
	batchSize   int
	workers     int
	windowDays  int
	staleHours  int

	payoutWindowDays int
	payoutBatchSize  int
}

// Payout-queue bounds.
//
// The entry condition is expressed in `created`, not in `cashout_time`: the
// comment handler writes `created` for every comment op, while `cashout_time`
// only exists once a comment has been rescanned — keying the queue on it made
// the queue self-locking (it could only match documents whose first rescan had
// already happened, and the payout fields it reads are exactly what that rescan
// overwrites).
//
// The 174h is the 168h cashout window plus a 6h buffer for the payout op to be
// ingested before the rescan goes looking for it. payoutWindowDays bounds the
// look-back so a running deployment cannot enqueue its entire back catalogue on
// the first tick; history older than the bound needs an explicit backfill, not
// an unbounded queue.
const (
	payoutSettleDelay       = 174 * time.Hour
	defaultPayoutWindowDays = 30
	defaultPayoutBatchSize  = 500
)

// NewCommentRescanner creates a new CommentRescanner from the processor context.
func NewCommentRescanner(ctx *Context) (*CommentRescanner, error) {
	interval, err := ctx.Cfg.CommentRescannerInterval()
	if err != nil {
		return nil, fmt.Errorf("invalid comment_rescanner.interval: %w", err)
	}

	batchSize := ctx.Cfg.Processor.CommentRescanner.BatchSize
	if batchSize <= 0 {
		batchSize = 100
	}

	workers := ctx.Cfg.Processor.CommentRescanner.Workers
	if workers <= 0 {
		workers = 5
	}

	windowDays := ctx.Cfg.Processor.CommentRescanner.WindowDays
	if windowDays <= 0 {
		windowDays = 3
	}

	staleHours := ctx.Cfg.Processor.CommentRescanner.StaleHours
	if staleHours <= 0 {
		staleHours = 6
	}

	payoutWindowDays := ctx.Cfg.Processor.CommentRescanner.PayoutWindowDays
	if payoutWindowDays <= 0 {
		payoutWindowDays = defaultPayoutWindowDays
	}

	payoutBatchSize := ctx.Cfg.Processor.CommentRescanner.PayoutBatchSize
	if payoutBatchSize <= 0 {
		payoutBatchSize = defaultPayoutBatchSize
	}

	db := ctx.MongoClient.Database()

	return &CommentRescanner{
		cfg:              ctx.Cfg,
		rpcClient:        ctx.RPCClient,
		commentCol:       db.Collection("comment"),
		statusCol:        db.Collection("status"),
		interval:         interval,
		batchSize:        batchSize,
		workers:          workers,
		windowDays:       windowDays,
		staleHours:       staleHours,
		payoutWindowDays: payoutWindowDays,
		payoutBatchSize:  payoutBatchSize,
	}, nil
}

// Run starts the rescanner loop. Blocks until ctx is cancelled.
func (r *CommentRescanner) Run(ctx context.Context) {
	log.Printf("[CommentRescanner] Started (interval=%s, batch=%d, workers=%d, window=%dd, stale=%dh)",
		r.interval, r.batchSize, r.workers, r.windowDays, r.staleHours)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("[CommentRescanner] Shutting down")
			return
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

// tick performs one rescan cycle.
func (r *CommentRescanner) tick(ctx context.Context) {
	// Skip during cold-start
	if r.isCatchingUp(ctx) {
		return
	}

	now := time.Now()
	maxDate := now.AddDate(0, 0, -r.windowDays)
	scanIgnore := now.Add(time.Duration(-r.staleHours) * time.Hour)

	// Queue 1: Recent posts needing rescan
	queue1 := r.findComments(ctx, bson.M{
		"created": bson.M{"$gt": maxDate},
		"scanned": bson.M{"$lt": scanIgnore},
	})

	// Queue 2: Past-payout comments needing rescan.
	//
	// The previous filter keyed on `cashout_time`, `mode` and `pending_payout_value`:
	// `cashout_time` and `depth` only exist after a first rescan, `mode` is an
	// empty string on every document this chain writes, and a settled comment
	// carries pending_payout_value 0 — so the queue matched nothing and no
	// comment was ever rescanned after its payout. The comment kept the estimate
	// the recent queue captured a few hours after publication (a comment created
	// on day D is last touched by queue 1 on day D+3, four days before it pays
	// out), which is why whole days of the labs/clients reward column read as
	// near-zero. See payoutQueueFilter for the replacement condition.
	queue2 := r.findCommentsWithSort(ctx, r.payoutQueueFilter(now), r.payoutBatchSize, bson.M{"created": 1})
	for i := range queue2 {
		queue2[i].Payout = true
	}

	// Bootstrap queue: comments that have never been rescanned (no depth field).
	// This handles the initial population of dynamic fields for comments created
	// by the comment handler (Batch 2) which only has op data, not get_content data.
	// Once a comment has depth, this query won't match it anymore.
	queue3 := r.findComments(ctx, bson.M{
		"depth": bson.M{"$exists": false},
	})

	// Combine and deduplicate
	all := deduplicateComments(append(append(queue1, queue2...), queue3...))

	if len(all) == 0 {
		return
	}

	log.Printf("[CommentRescanner] Rescanning %d comments (recent=%d, payout=%d, bootstrap=%d)",
		len(all), len(queue1), len(queue2), len(queue3))

	// Process with bounded concurrency
	r.processBatch(ctx, all)
}

// payoutMaxAttempts caps how often the queue retries a comment whose
// get_content call keeps failing before it gives up on it.
const payoutMaxAttempts = 3

// payoutQueueFilter selects the comments whose payout has settled and that have
// not been rescanned since.
//
// Every field in it is written by the comment handler or by this rescanner's
// marker, never by the payout it is looking for: an entry condition that
// depends on the state the queue is supposed to produce cannot fire.
//
// Replies are included on purpose — they pay out on the same 7-day clock, and
// the boards that read payouts (clients rewards, rshares) count them.
//
// `$not: {$gte: n}` is used instead of `{$lt: n}` because it also matches a
// document without the field at all — the normal state of every comment the
// queue has never tried.
func (r *CommentRescanner) payoutQueueFilter(now time.Time) bson.M {
	return bson.M{
		"created": bson.M{
			"$lt":  now.Add(-payoutSettleDelay),
			"$gte": now.AddDate(0, 0, -r.payoutWindowDays),
		},
		"payout_scanned_at":    bson.M{"$exists": false},
		"payout_scan_attempts": bson.M{"$not": bson.M{"$gte": payoutMaxAttempts}},
	}
}

// markPayoutScanned records the outcome of a payout-queue rescan.
//
// Success writes `payout_scanned_at`, which is the only thing that removes a
// comment from the queue and therefore the only field that may be read as "this
// document's payout fields are final".
//
// Failure increments `payout_scan_attempts` instead: the queue is ordered
// oldest-first, so retrying a transient node error on the next tick must not
// mean losing the comment forever, and giving up must not mean letting one
// unfetchable document (deleted, or a permlink the node keeps rejecting) hold
// the head of the queue and freeze every later payout behind it. After
// payoutMaxAttempts failures the filter stops selecting it, and
// `payout_scan_error` keeps it findable for a repair pass.
func (r *CommentRescanner) markPayoutScanned(ctx context.Context, ref commentRef, rescanErr error) {
	set := bson.M{}
	update := bson.M{}
	if rescanErr != nil {
		update["$inc"] = bson.M{"payout_scan_attempts": 1}
		set["payout_scan_error"] = rescanErr.Error()
	} else {
		set["payout_scanned_at"] = time.Now().UTC()
	}
	update["$set"] = set

	if _, err := r.commentCol.UpdateOne(ctx,
		bson.M{"_id": ref.Author + "/" + ref.Permlink},
		update,
	); err != nil {
		log.Printf("[CommentRescanner] Failed to record payout scan for %s/%s: %v", ref.Author, ref.Permlink, err)
	}
}

// findComments queries the comment collection for documents matching the filter.
// Returns a slice of {author, permlink} pairs.
func (r *CommentRescanner) findComments(ctx context.Context, filter bson.M) []commentRef {
	return r.findCommentsWithSort(ctx, filter, r.batchSize, bson.M{"scanned": 1})
}

// findCommentsWithSort is findComments with an explicit batch size and sort
// order. The sort decides which documents a batch covers when the queue is
// longer than one batch: the recent queue drains by staleness, the payout queue
// by creation time so the oldest unsettled payout is finalised first.
func (r *CommentRescanner) findCommentsWithSort(ctx context.Context, filter bson.M, limit int, sort bson.M) []commentRef {
	cursor, err := r.commentCol.Find(ctx, filter,
		options.Find().
			SetProjection(bson.M{"author": 1, "permlink": 1}).
			SetSort(sort).
			SetLimit(int64(limit)),
	)
	if err != nil {
		log.Printf("[CommentRescanner] Error querying comments: %v", err)
		return nil
	}
	defer cursor.Close(ctx)

	var results []struct {
		Author   string `bson:"author"`
		Permlink string `bson:"permlink"`
	}
	if err := cursor.All(ctx, &results); err != nil {
		log.Printf("[CommentRescanner] Error decoding comments: %v", err)
		return nil
	}

	refs := make([]commentRef, 0, len(results))
	for _, r := range results {
		refs = append(refs, commentRef{Author: r.Author, Permlink: r.Permlink})
	}
	return refs
}

// processBatch rescan comments with a bounded worker pool.
func (r *CommentRescanner) processBatch(ctx context.Context, refs []commentRef) {
	sem := make(chan struct{}, r.workers) // bounded concurrency
	var wg sync.WaitGroup
	success := 0
	failed := 0
	var mu sync.Mutex

	for _, ref := range refs {
		select {
		case <-ctx.Done():
			break
		default:
		}

		wg.Add(1)
		go func(ref commentRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			err := r.rescanOne(ctx, ref)
			if ref.Payout {
				// Written after the rescan so `payout_scanned_at` is at least as
				// late as the payout snapshot it certifies.
				r.markPayoutScanned(ctx, ref, err)
			}
			mu.Lock()
			if err != nil {
				failed++
			} else {
				success++
			}
			mu.Unlock()
		}(ref)
	}

	wg.Wait()

	if success > 0 || failed > 0 {
		log.Printf("[CommentRescanner] Rescanned %d comments (%d success, %d failed)",
			success+failed, success, failed)
	}
}

// rescanOne calls get_content for a single comment and updates the document.
func (r *CommentRescanner) rescanOne(ctx context.Context, ref commentRef) error {
	content, err := r.rpcClient.GetContent(ref.Author, ref.Permlink)
	if err != nil {
		log.Printf("[CommentRescanner] get_content failed for %s/%s: %v", ref.Author, ref.Permlink, err)
		return err
	}

	doc := processContent(content)

	id := ref.Author + "/" + ref.Permlink
	_, err = r.commentCol.UpdateOne(ctx,
		bson.M{"_id": id},
		bson.M{"$set": doc},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("[CommentRescanner] Failed to update comment %s: %v", id, err)
		return err
	}
	return nil
}

// isCatchingUp checks if the processor is still behind the sync cursor.
// Same logic as AccountRefresher.isCatchingUp.
func (r *CommentRescanner) isCatchingUp(ctx context.Context) bool {
	var statusDoc struct {
		Value uint32 `bson:"value"`
	}
	err := r.statusCol.FindOne(ctx, bson.M{"_id": "processor_height"}).Decode(&statusDoc)
	if err != nil {
		return true
	}

	// Fallback: read latest block from blocks collection
	var blockDoc struct {
		ID uint32 `bson:"_id"`
	}
	err = r.statusCol.Database().Collection("blocks").FindOne(ctx,
		bson.M{},
		options.FindOne().SetSort(bson.D{{Key: "_id", Value: -1}}),
	).Decode(&blockDoc)
	if err != nil {
		return true
	}

	return blockDoc.ID-statusDoc.Value > coldStartThreshold
}

// --- Content field transformations (mirrors legacy sync.py update_comment:320-358) ---

// processContent transforms a typed get_content result into a MongoDB document.
// Uses JSON reflection (marshal → unmarshal to map → transform) to stay
// struct-shape-agnostic, same pattern as processAccount in account_refresher.go.
func processContent(content *protocolapi.Content) bson.M {
	// Marshal typed struct → JSON → map for field-level transformation
	raw, err := json.Marshal(content)
	if err != nil {
		log.Printf("[CommentRescanner] Failed to marshal content: %v", err)
		return bson.M{}
	}

	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Printf("[CommentRescanner] Failed to unmarshal content: %v", err)
		return bson.M{}
	}

	// Transform active_votes: rshares/weight → float, time → parsed date
	if votes, ok := m["active_votes"].([]interface{}); ok {
		for _, v := range votes {
			if vote, ok := v.(map[string]interface{}); ok {
				transformRawMsgToFloat(vote, "rshares")
				transformRawMsgToFloat(vote, "weight")
				if t, ok := vote["time"].(string); ok && t != "" {
					if parsed, err := time.Parse(steemDateFormat, t); err == nil {
						vote["time"] = parsed
					}
				}
			}
		}
	}

	// Float-cast numeric string/raw fields (legacy float_keys)
	for _, key := range []string{"author_reputation", "net_rshares", "children_abs_rshares", "abs_rshares", "vote_rshares"} {
		transformRawMsgToFloat(m, key)
	}

	// Parse asset strings → float (legacy split_float_keys)
	for _, key := range []string{
		"total_pending_payout_value", "pending_payout_value",
		"max_accepted_payout", "total_payout_value", "curator_payout_value",
	} {
		transformAssetValue(m, key)
	}

	// Derive index fields BEFORE transformDate (created is still a string here)
	if author, ok := m["author"].(string); ok {
		m["author_lower"] = strings.ToLower(author)
	}
	if category, ok := m["category"].(string); ok {
		m["category_lower"] = strings.ToLower(category)
	}
	if createdStr, ok := m["created"].(string); ok && len(createdStr) >= 10 {
		m["date_idx"] = createdStr[:10] // "2024-01-08T10:30:00" → "2024-01-08"
	}

	// Parse date fields (legacy date_keys) — after derive, created becomes time.Time
	for _, key := range []string{"active", "created", "cashout_time", "last_payout", "last_update", "max_cashout_time"} {
		transformDate(m, key)
	}

	// Parse json_metadata
	if jm, ok := m["json_metadata"].(string); ok && jm != "" {
		var parsed interface{}
		if err := json.Unmarshal([]byte(jm), &parsed); err == nil {
			m["json_metadata"] = parsed
		}
	}

	// Two timestamps, two writers — never read one as the other:
	//
	//   scanned      written by the comment handler (every comment op, edits
	//                included) AND by this rescanner, so it only means "the
	//                document was last written".
	//   rescanned_at written only here, so it means "the active_votes in this
	//                document were refreshed at this instant". The web rshares
	//                board states its freshness from this field.
	now := time.Now().UTC()
	m["scanned"] = now
	m["rescanned_at"] = now

	return m
}

// transformRawMsgToFloat converts a numeric string or json.RawMessage to float64 in place.
func transformRawMsgToFloat(m map[string]interface{}, key string) {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case string:
			m[key] = parseFloatSafe(val)
		case float64:
			// already numeric
		case json.RawMessage:
			m[key] = parseFloatSafe(string(val))
		}
	}
}

// --- Helpers ---

// commentRef is a reference to a comment document by author/permlink.
// Payout marks a ref that came from the payout queue, so the caller knows to
// write the payout marker once the attempt is over.
type commentRef struct {
	Author   string
	Permlink string
	Payout   bool
}

// deduplicateComments removes duplicate author/permlink pairs, keeping the union
// of the queue flags: a never-rescanned comment is selected by both the bootstrap
// queue and (once it is old enough) the payout queue, and dropping the payout
// flag with the duplicate would leave it unscanned by the payout queue forever,
// because the marker is only written for refs that carry the flag.
func deduplicateComments(refs []commentRef) []commentRef {
	seen := make(map[string]int, len(refs))
	result := make([]commentRef, 0, len(refs))
	for _, r := range refs {
		key := r.Author + "/" + r.Permlink
		if idx, ok := seen[key]; ok {
			result[idx].Payout = result[idx].Payout || r.Payout
			continue
		}
		seen[key] = len(result)
		result = append(result, r)
	}
	return result
}
