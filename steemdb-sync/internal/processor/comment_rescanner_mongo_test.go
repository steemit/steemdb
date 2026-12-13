package processor

import (
	"context"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// testMongoURI returns the integration-test MongoDB URI, or "" when unset.
func testMongoURI() string {
	return os.Getenv("STEEMDB_TEST_MONGO_URI")
}

// TestPayoutQueueSelectionAgainstMongo runs the payout queue's filter against a
// real MongoDB and pins which documents it selects, and in which order.
//
// The queue is the only thing that ever replaces a comment's pre-payout estimate
// with its final payout, and the condition it used to carry (`mode` in
// first_payout/second_payout, `cashout_time` in the past, `pending_payout_value`
// > 0, `depth` = 0) selected nothing on this chain: `mode` is written empty by
// every get_content snapshot, and the other three fields only exist after the
// rescan the queue is supposed to trigger. Every wanted fixture below is a shape
// that the old filter silently dropped.
func TestPayoutQueueSelectionAgainstMongo(t *testing.T) {
	uri := testMongoURI()
	if uri == "" {
		t.Skip("no test mongo configured (STEEMDB_TEST_MONGO_URI)")
	}

	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Disconnect(ctx)

	db := client.Database("steemdb_processor_rescanner_test")
	if err := db.Drop(ctx); err != nil {
		t.Fatalf("drop: %v", err)
	}

	now := time.Now().UTC()
	oldest := now.Add(-12 * 24 * time.Hour) // settled, first in queue order
	middle := now.Add(-10 * 24 * time.Hour) // settled, reply
	newest := now.Add(-8 * 24 * time.Hour)  // settled, never rescanned at all
	retryAt := now.Add(-11 * 24 * time.Hour) // settled, one failed attempt so far
	fresh := now.Add(-2 * 24 * time.Hour)    // still inside the payout window
	stale := now.Add(-45 * 24 * time.Hour)   // outside the look-back bound

	docs := []interface{}{
		bson.M{"_id": "wanted/post", "author": "wanted", "permlink": "post", "created": oldest,
			"depth": 0, "mode": "", "pending_payout_value": 0.0, "total_payout_value": 12.5},
		bson.M{"_id": "wanted/reply", "author": "wanted", "permlink": "reply", "created": middle,
			"depth": 1, "parent_author": "someone", "pending_payout_value": 0.0},
		// Never rescanned: no depth, no cashout_time, no mode — the shape the
		// old entry condition could never match.
		bson.M{"_id": "unscanned/post", "author": "unscanned", "permlink": "post", "created": newest},
		// Marker already written.
		bson.M{"_id": "done/post", "author": "done", "permlink": "post", "created": oldest,
			"payout_scanned_at": now.Add(-time.Hour)},
		// Failed once or twice: still retried.
		bson.M{"_id": "retry/post", "author": "retry", "permlink": "post", "created": retryAt,
			"payout_scan_attempts": 2},
		// Given up on: retried up to the cap, then left for a repair pass.
		bson.M{"_id": "exhausted/post", "author": "exhausted", "permlink": "post", "created": oldest,
			"payout_scan_attempts": payoutMaxAttempts},
		// Payout has not settled yet.
		bson.M{"_id": "fresh/post", "author": "fresh", "permlink": "post", "created": fresh},
		// Older than the look-back bound.
		bson.M{"_id": "stale/post", "author": "stale", "permlink": "post", "created": stale},
	}
	if _, err := db.Collection("comment").InsertMany(ctx, docs); err != nil {
		t.Fatalf("insert: %v", err)
	}

	r := &CommentRescanner{commentCol: db.Collection("comment"), payoutWindowDays: 30}
	refs := r.findCommentsWithSort(ctx, r.payoutQueueFilter(now), defaultPayoutBatchSize, bson.M{"created": 1})

	got := make([]string, 0, len(refs))
	for _, ref := range refs {
		got = append(got, ref.Author+"/"+ref.Permlink)
	}

	// Oldest first: the batch limit may truncate the tail, and an unsettled
	// payout that is older must not wait behind a younger one.
	want := []string{"wanted/post", "retry/post", "wanted/reply", "unscanned/post"}
	if len(got) != len(want) {
		t.Fatalf("selected %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("selected %v, want %v (oldest first)", got, want)
		}
	}
}
