package handlers

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM227: a failed AI derive removes the asset DeriveAsset created up front.

const derivedAssetID = "dddddddd-0000-0000-0000-0000000000a1"

// deriveHarness runs runDerive against fakes: the source download, the AI
// step and fakeStudio's audio ingest; remove records calls together with the
// job's state at that moment.
type deriveHarness struct {
	mu          sync.Mutex
	jobs        *services.JobManager
	studio      *fakeStudio
	downloadErr error
	aiErr       error
	removed     []string
	jobAtRemove []models.JobStatus
	jobID       string
}

func (h *deriveHarness) steps() deriveSteps {
	return deriveSteps{
		download: func(_ context.Context, _, path string) error {
			if h.downloadErr != nil {
				return h.downloadErr
			}
			return os.WriteFile(path, voiceTestWav, 0o644)
		},
		transform: func(_ context.Context, _, _, _, out string) error {
			if h.aiErr != nil {
				return h.aiErr
			}
			return os.WriteFile(out, voiceTestWav, 0o644)
		},
		audio: h.studio.ingestAudioSteps(),
		remove: func(id string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.removed = append(h.removed, id)
			h.jobAtRemove = append(h.jobAtRemove, h.statusOfLastJob())
		},
	}
}

func (h *deriveHarness) statusOfLastJob() models.JobStatus {
	j, err := h.jobs.GetJob(h.jobID)
	if err != nil {
		return ""
	}
	return j.Status
}

func (h *deriveHarness) run(t *testing.T) *models.ConversionJob {
	t.Helper()
	job := h.jobs.CreateJob(models.OriginalFileInfo{Name: "song — music", Type: "audio/wav"}, map[string]interface{}{"mode": "studio_derive"})
	h.jobID = job.ID
	asset := &models.StudioAsset{ID: derivedAssetID, DurationSeconds: 3}
	runDerive(retention.Scope{}, h.jobs, h.steps(), t.TempDir(), time.Minute, job.ID, asset,
		"studio/20261210/sess-1/src.mp3", "studio/20261210/sess-1/derived.wav", models.StudioDeriveSplitInstrumental)
	got, err := h.jobs.GetJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func newDeriveHarness() *deriveHarness {
	return &deriveHarness{jobs: services.NewJobManager(), studio: newFakeStudio()}
}

// Every failure after the row exists fails the job with the user-safe message
// first, then removes exactly the derived asset, once.
func TestDeriveFailureRemovesTheDerivedAsset(t *testing.T) {
	cases := map[string]struct {
		set     func(*deriveHarness)
		wantErr string
	}{
		"download":        {func(h *deriveHarness) { h.downloadErr = errors.New("NoSuchKey") }, "Failed to download source media"},
		"ai step":         {func(h *deriveHarness) { h.aiErr = errors.New("demucs exited 1") }, "demucs exited 1"},
		"ingest upload":   {func(h *deriveHarness) { h.studio.uploadErr = errors.New("s3 down") }, "Failed to store the result"},
		"ingest generate": {func(h *deriveHarness) { h.studio.genErr = errors.New("audio proxy: ffmpeg exit 1") }, "audio proxy: ffmpeg exit 1"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newDeriveHarness()
			tc.set(h)
			job := h.run(t)
			if job.Status != models.StatusFailed || job.Error != tc.wantErr {
				t.Fatalf("job %s %q, want failed %q", job.Status, job.Error, tc.wantErr)
			}
			if len(h.removed) != 1 || h.removed[0] != derivedAssetID {
				t.Fatalf("removed %v, want exactly the derived asset once", h.removed)
			}
			if h.jobAtRemove[0] != models.StatusFailed {
				t.Fatalf("the job must be failed before the asset is removed (client sees the error first); was %s", h.jobAtRemove[0])
			}
		})
	}
}

// A partial ingest (WAV stored, proxy step failed) still removes the asset:
// the sweeper takes the WAV and anything registered under it.
func TestDerivePartialIngestStillRemoves(t *testing.T) {
	h := newDeriveHarness()
	h.studio.genErr = errors.New("audio proxy: ffmpeg exit 1")
	h.run(t)
	if _, stored := h.studio.uploaded["studio/20261210/sess-1/derived.wav"]; !stored {
		t.Fatal("the WAV upload should have happened before the proxy step")
	}
	if len(h.removed) != 1 {
		t.Fatalf("removed %v", h.removed)
	}
}

func TestDeriveSuccessKeepsTheAsset(t *testing.T) {
	h := newDeriveHarness()
	job := h.run(t)
	if job.Status != models.StatusCompleted || !strings.HasSuffix(job.ResultURL, "/"+derivedAssetID+"/proxy") {
		t.Fatalf("job %s %q", job.Status, job.ResultURL)
	}
	if len(h.removed) != 0 {
		t.Fatalf("a successful derive removed %v", h.removed)
	}
	if h.studio.recorded[derivedAssetID].ProxyKey == "" {
		t.Fatal("proxy not recorded")
	}
}

// removeFailedDerive goes through the bin's delete path: the asset's own
// ledger row (studio_asset, locator = id), and the row itself when the sweep
// left nothing pending.
func TestRemoveFailedDeriveUsesTheAssetDeletePath(t *testing.T) {
	f := &fakeData{expire: retention.ExpireResult{Matched: 1, Objects: 2}}
	sh := &StudioHandler{}
	sh.SetDeletion(f, f)
	sh.removeFailedDerive(derivedAssetID)
	if len(f.filters) != 1 || f.filters[0] != (telemetry.LedgerFilter{AssetID: derivedAssetID}) {
		t.Fatalf("filters %+v", f.filters)
	}
	if len(f.assetRowDel) != 1 || f.assetRowDel[0] != derivedAssetID {
		t.Fatalf("row deletes %v", f.assetRowDel)
	}

	// No deletion wiring: logged, nothing panics (the hourly rule is the backstop).
	(&StudioHandler{}).removeFailedDerive(derivedAssetID)
}

// --- the hourly rule ---------------------------------------------------------

type fakeOrphanStore struct {
	*fakeData
	count   int64
	ids     []string
	cutoffs []time.Time
	limit   int
}

func (f *fakeOrphanStore) CountDeriveOrphanAssets(_ context.Context, cutoff time.Time) (int64, error) {
	f.cutoffs = append(f.cutoffs, cutoff)
	return f.count, nil
}

func (f *fakeOrphanStore) DeriveOrphanAssetIDs(_ context.Context, cutoff time.Time, limit int) ([]string, error) {
	f.cutoffs = append(f.cutoffs, cutoff)
	f.limit = limit
	return f.ids, nil
}

func TestDeriveOrphanRuleDryRunOnlyCounts(t *testing.T) {
	st := &fakeOrphanStore{fakeData: &fakeData{}, count: 7}
	c := NewStudioDeriveOrphanCleaner(st.fakeData, st, nil, "", 6*time.Hour, quiet)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	n, err := c.SweepDeriveOrphans(context.Background(), true)
	if err != nil || n != 7 {
		t.Fatalf("%d %v", n, err)
	}
	if len(st.filters) != 0 || len(st.assetRowDel) != 0 {
		t.Fatalf("dry run deleted something: %+v %v", st.filters, st.assetRowDel)
	}
	if want := now.Add(-DeriveOrphanMinAge); !st.cutoffs[0].Equal(want) {
		t.Fatalf("cutoff %s want %s", st.cutoffs[0], want)
	}
}

func TestDeriveOrphanRuleDeletesThroughTheAssetPath(t *testing.T) {
	st := &fakeOrphanStore{fakeData: &fakeData{expire: retention.ExpireResult{Matched: 1, Objects: 1}},
		ids: []string{"a1", "a2", "a3"}}
	c := NewStudioDeriveOrphanCleaner(st.fakeData, st, nil, "", 6*time.Hour, quiet)
	n, err := c.SweepDeriveOrphans(context.Background(), false)
	if err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	if st.limit != DeriveOrphanBatch {
		t.Fatalf("limit %d", st.limit)
	}
	if len(st.filters) != 3 || st.filters[1].AssetID != "a2" || st.filters[1].ProjectID != "" {
		t.Fatalf("each id must be swept by its own asset filter: %+v", st.filters)
	}
	// A pending sweep (S3 failure) is not counted as deleted.
	st2 := &fakeOrphanStore{fakeData: &fakeData{expire: retention.ExpireResult{Matched: 1, Pending: 1}}, ids: []string{"a1"}}
	c2 := NewStudioDeriveOrphanCleaner(st2.fakeData, st2, nil, "", time.Hour, quiet)
	if n, _ := c2.SweepDeriveOrphans(context.Background(), false); n != 0 {
		t.Fatalf("pending counted as deleted: %d", n)
	}
}

// The age floor never undercuts a derive that may still be running.
func TestDeriveOrphanRuleAgeCoversTheCommandTimeout(t *testing.T) {
	if c := NewStudioDeriveOrphanCleaner(nil, nil, nil, "", 6*time.Hour, quiet); c.minAge != DeriveOrphanMinAge {
		t.Fatalf("6 h timeout: %s", c.minAge)
	}
	if c := NewStudioDeriveOrphanCleaner(nil, nil, nil, "", 48*time.Hour, quiet); c.minAge != 49*time.Hour {
		t.Fatalf("48 h timeout: %s", c.minAge)
	}
	if n, err := NewStudioDeriveOrphanCleaner(nil, nil, nil, "", 0, quiet).SweepDeriveOrphans(context.Background(), false); n != 0 || err != nil {
		t.Fatalf("unwired cleaner must be a no-op: %d %v", n, err)
	}
}

// The rule matches only names deriveAssetName produces.
func TestDeriveAssetNameUsesTheSharedSuffixes(t *testing.T) {
	for _, op := range models.StudioDeriveOperations {
		name := deriveAssetName("Song.mp3", op)
		if name != "Song"+models.StudioDeriveNameSuffixes[op] {
			t.Errorf("%s: %q", op, name)
		}
	}
	if got := deriveAssetName("Song.mp3", "other"); got != "Song — derived" {
		t.Errorf("fallback %q", got)
	}
}
