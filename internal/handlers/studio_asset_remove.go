package handlers

import (
	"context"
	"log"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
)

// MM227: one way to remove a Darkroom asset. The bin's Delete (after its
// ownership check), a failed AI derive (the asset it created up front) and the
// hourly derive-orphan rule all go through removeStudioAsset, so the row, its
// S3 keys and their ledger rows always leave together.

// studioAssetRowStore is the slice of the deletion store removeStudioAsset
// needs for an asset with no ledger row (created before MM22, or whose
// registration failed). ProjectDeleteStore satisfies it.
type studioAssetRowStore interface {
	StudioAssetKeys(ctx context.Context, assetID string) ([]string, bool, error)
	DeleteStudioAssetRow(ctx context.Context, assetID string) error
}

// removeStudioAsset deletes one asset: the sweeper's studio_asset deleter
// through ExpireNow (the row's keys plus every ledger-registered derivative,
// those s3_object rows stamped, then the row), or, when no ledger row matched,
// the row's own keys and then the row. Callers prove ownership first or are
// the system. Pending counts what is left for the ticker to finish.
func removeStudioAsset(ctx context.Context, expirer Expirer, store studioAssetRowStore,
	deleteKeys func(context.Context, []string) int, id string) (retention.ExpireResult, error) {
	res, err := expirer.ExpireNow(ctx, ledgerFilterForAsset(id))
	if err != nil {
		return res, err
	}
	if res.Matched == 0 {
		// Pre-ledger asset: no ledger row to sweep. Remove its objects, then the row.
		keys, rowFound, kerr := store.StudioAssetKeys(ctx, id)
		if kerr == nil && rowFound {
			failed := deleteKeys(ctx, keys)
			if failed == 0 {
				if derr := store.DeleteStudioAssetRow(ctx, id); derr != nil {
					res.Pending++
				} else {
					res.Objects += len(keys)
				}
			} else {
				res.Pending += failed
			}
		} else if kerr != nil {
			res.Pending++
		}
		return res, nil
	}
	// The ledger row is gone only when the sweep finished; make sure the row
	// itself does not linger if the sweeper skipped it.
	if res.Pending == 0 {
		_ = store.DeleteStudioAssetRow(ctx, id)
	}
	return res, nil
}

// deleteS3KeysBestEffort deletes keys from S3 and returns how many failed.
func deleteS3KeysBestEffort(ctx context.Context, client *s3.Client, bucket string, keys []string) int {
	if client == nil || bucket == "" {
		return len(keys)
	}
	failed := 0
	for _, k := range keys {
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(bucket), Key: aws.String(k),
		}); err != nil {
			log.Printf("studio: legacy asset key delete failed (%s): %v", k, err)
			failed++
		}
	}
	return failed
}

// removeFailedDerive deletes the asset a derive job created up front, after
// the job was marked failed (so the client already has the error). It runs on
// its own context: the job's may be the one that timed out. A failure is only
// logged; the hourly derive-orphan rule tries again a day later.
func (h *StudioHandler) removeFailedDerive(assetID string) {
	if h.expirer == nil || h.projectStore == nil {
		log.Printf("studio derive: cannot remove failed asset %s (deletion not wired); the hourly derive-orphan rule will", assetID)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	defer cancel()
	res, err := removeStudioAsset(ctx, h.expirer, h.projectStore, h.deleteKeysBestEffort, assetID)
	if err != nil {
		log.Printf("studio derive: removing failed asset %s: %v (the hourly derive-orphan rule retries)", assetID, err)
		return
	}
	log.Printf("studio derive: removed failed asset %s (objects %d, pending %d)", assetID, res.Objects, res.Pending)
}

// --- the hourly derive-orphan rule -------------------------------------------

// DeriveOrphanBatch caps the assets one pass deletes; a backlog clears over
// the following hours.
const DeriveOrphanBatch = 100

// DeriveOrphanMinAge is the youngest a derived asset with no proxy may be
// before the rule treats it as left behind by a failed run. A derive job never
// outlives COMMAND_TIMEOUT_SECONDS (6 h by default); NewStudioDeriveOrphanCleaner
// takes the longer of this and that timeout plus an hour.
const DeriveOrphanMinAge = 24 * time.Hour

// StudioDeriveOrphanStore is what the rule reads and deletes through.
type StudioDeriveOrphanStore interface {
	studioAssetRowStore
	CountDeriveOrphanAssets(ctx context.Context, cutoff time.Time) (int64, error)
	DeriveOrphanAssetIDs(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
}

// StudioDeriveOrphanCleaner deletes the assets failed AI derives left in
// projects before MM227 (and any whose removal at failure time did not
// finish). The cleanup worker runs it with the hourly purges.
type StudioDeriveOrphanCleaner struct {
	expirer    Expirer
	store      StudioDeriveOrphanStore
	deleteKeys func(context.Context, []string) int
	minAge     time.Duration
	logger     *slog.Logger
	now        func() time.Time
}

// NewStudioDeriveOrphanCleaner builds the rule. commandTimeout is the longest
// a derive job may run; nil expirer or store makes every pass a no-op.
func NewStudioDeriveOrphanCleaner(expirer Expirer, store StudioDeriveOrphanStore, client *s3.Client, bucket string,
	commandTimeout time.Duration, logger *slog.Logger) *StudioDeriveOrphanCleaner {
	if logger == nil {
		logger = slog.Default()
	}
	age := DeriveOrphanMinAge
	if commandTimeout+time.Hour > age {
		age = commandTimeout + time.Hour
	}
	return &StudioDeriveOrphanCleaner{
		expirer: expirer, store: store, minAge: age, logger: logger, now: time.Now,
		deleteKeys: func(ctx context.Context, keys []string) int {
			return deleteS3KeysBestEffort(ctx, client, bucket, keys)
		},
	}
}

// SweepDeriveOrphans runs one pass. In dry run it counts the matching assets
// and changes nothing; otherwise it deletes up to DeriveOrphanBatch of them
// through removeStudioAsset and returns how many are fully gone.
func (c *StudioDeriveOrphanCleaner) SweepDeriveOrphans(ctx context.Context, dryRun bool) (int64, error) {
	if c == nil || c.expirer == nil || c.store == nil {
		return 0, nil
	}
	cutoff := c.now().UTC().Add(-c.minAge)
	if dryRun {
		n, err := c.store.CountDeriveOrphanAssets(ctx, cutoff)
		if err != nil {
			return 0, err
		}
		if n > 0 {
			c.logger.Info("retention: derive orphans (dry run, nothing deleted)", "wouldDelete", n)
		}
		return n, nil
	}
	ids, err := c.store.DeriveOrphanAssetIDs(ctx, cutoff, DeriveOrphanBatch)
	if err != nil {
		return 0, err
	}
	var deleted int64
	var failed int
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		res, err := removeStudioAsset(ctx, c.expirer, c.store, c.deleteKeys, id)
		if err != nil || res.Pending > 0 {
			failed++
			continue
		}
		deleted++
	}
	if len(ids) > 0 {
		c.logger.Info("retention: derive orphans removed", "deleted", deleted, "failed", failed, "selected", len(ids))
	}
	return deleted, nil
}
