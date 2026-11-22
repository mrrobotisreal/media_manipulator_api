package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// countingOutcomes records ConversionJob calls (the metrics.Registry slice).
type countingOutcomes struct {
	mu    sync.Mutex
	calls map[[2]string]int
}

func (c *countingOutcomes) ConversionJob(family, status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls == nil {
		c.calls = map[[2]string]int{}
	}
	c.calls[[2]string{family, status}]++
}

func (c *countingOutcomes) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.calls {
		n += v
	}
	return n
}

func (c *countingOutcomes) get(family, status string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[[2]string{family, status}]
}

func outcomeJobManager() (*JobManager, *countingOutcomes) {
	jm := NewJobManager()
	c := &countingOutcomes{}
	jm.SetOutcomeCounter(c) // no recorder, no emitter, no notifier: the metric alone must count
	return jm, c
}

func newJobWithFacts(jm *JobManager, facts JobFacts) *models.ConversionJob {
	job := jm.CreateJob(models.OriginalFileInfo{Name: "x.png"}, nil)
	jm.RecordJobCreated(context.Background(), job.ID, JobOwner{}, facts)
	return job
}

// Four terminal-ish setters on one job count it once.
func TestConversionJobCountedOncePerJob(t *testing.T) {
	jm, c := outcomeJobManager()
	job := newJobWithFacts(jm, JobFacts{Tool: "convert", MediaKind: "image"})
	_ = jm.UpdateJobStatus(job.ID, models.StatusProcessing)
	if c.total() != 0 {
		t.Fatal("a processing transition must not count")
	}
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted)
	_ = jm.SetResultMetadata(job.ID, "k", "out.webp", time.Now().Add(time.Hour))
	_ = jm.UpdateJobResult(job.ID, "/api/download/x")
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted)
	if c.total() != 1 || c.get(FamilyImage, "completed") != 1 {
		t.Fatalf("calls = %v, want one image/completed", c.calls)
	}
	// A later failure on the same job (a second path re-marking it) still does not count again.
	_ = jm.UpdateJobError(job.ID, "late")
	if c.total() != 1 {
		t.Fatalf("calls = %v after re-mark, want still 1", c.calls)
	}
}

func TestConversionJobFailedFamily(t *testing.T) {
	jm, c := outcomeJobManager()
	job := newJobWithFacts(jm, JobFacts{Tool: "studio_export", MediaKind: "video"})
	_ = jm.UpdateJobError(job.ID, "ffmpeg exit 1")
	_ = jm.UpdateJobStatus(job.ID, models.StatusFailed)
	if c.total() != 1 || c.get(FamilyStudio, "failed") != 1 {
		t.Fatalf("calls = %v, want one studio/failed", c.calls)
	}
}

func TestConversionJobWithoutFactsIsOther(t *testing.T) {
	jm, c := outcomeJobManager()
	job := jm.CreateJob(models.OriginalFileInfo{Name: "x"}, nil) // no RecordJobCreated
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted)
	if c.get(FamilyOther, "completed") != 1 || c.total() != 1 {
		t.Fatalf("calls = %v, want one other/completed", c.calls)
	}
}

// The terminal analytics event consumes emitOwners; the metric must still find
// the facts (factsByJob is a sibling with the job's lifetime).
func TestConversionJobFamilySurvivesTerminalEmit(t *testing.T) {
	jm, c := outcomeJobManager()
	jm.SetAnalyticsEmitter(&stubAnalytics{})
	job := newJobWithFacts(jm, JobFacts{Tool: "photo_heal", MediaKind: "image"})
	if _, ok := jm.takeJobOwner(job.ID); !ok {
		t.Fatal("owner should be remembered")
	}
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted)
	if c.get(FamilyPhoto, "completed") != 1 {
		t.Fatalf("calls = %v, want photo/completed", c.calls)
	}
}

func TestConversionJobNoCounterIsNoop(t *testing.T) {
	jm := NewJobManager()
	job := newJobWithFacts(jm, JobFacts{Tool: "convert", MediaKind: "image"})
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted) // must not panic
	jm.emitMu.RLock()
	defer jm.emitMu.RUnlock()
	if len(jm.countedTerminal) != 0 {
		t.Fatal("nothing should be marked counted without a counter")
	}
}

func TestCountedTerminalSweptByCleanup(t *testing.T) {
	jm, _ := outcomeJobManager()
	old := newJobWithFacts(jm, JobFacts{Tool: "convert", MediaKind: "image"})
	live := newJobWithFacts(jm, JobFacts{Tool: "convert", MediaKind: "video"})
	_ = jm.UpdateJobStatus(old.ID, models.StatusCompleted)
	_ = jm.UpdateJobStatus(live.ID, models.StatusProcessing)
	jm.mu.Lock()
	past := time.Now().UTC().Add(-48 * time.Hour)
	jm.jobs[old.ID].CompletedAt = &past
	jm.mu.Unlock()

	jm.CleanupOldJobs(24 * time.Hour)

	jm.emitMu.RLock()
	_, counted := jm.countedTerminal[old.ID]
	_, oldFacts := jm.factsByJob[old.ID]
	_, liveFacts := jm.factsByJob[live.ID]
	jm.emitMu.RUnlock()
	if counted || oldFacts {
		t.Fatal("countedTerminal / factsByJob must be swept with the job")
	}
	if !liveFacts {
		t.Fatal("a live job keeps its facts")
	}

	// ForgetJob drops both as well.
	_ = jm.UpdateJobStatus(live.ID, models.StatusFailed)
	jm.ForgetJob(live.ID)
	jm.emitMu.RLock()
	defer jm.emitMu.RUnlock()
	if len(jm.countedTerminal) != 0 || len(jm.factsByJob) != 0 {
		t.Fatalf("ForgetJob left counted=%d facts=%d", len(jm.countedTerminal), len(jm.factsByJob))
	}
}

func TestProcessingJobsCarriesFamily(t *testing.T) {
	jm, _ := outcomeJobManager()
	a := newJobWithFacts(jm, JobFacts{Tool: "video_summary", MediaKind: "video"})
	b := jm.CreateJob(models.OriginalFileInfo{Name: "y"}, nil)
	pending := newJobWithFacts(jm, JobFacts{Tool: "convert", MediaKind: "image"})
	_ = jm.UpdateJobStatus(a.ID, models.StatusProcessing)
	_ = jm.UpdateJobStatus(b.ID, models.StatusProcessing)
	_ = pending
	got := map[string]int{}
	for _, p := range jm.ProcessingJobs() {
		got[p.Family]++
		if p.CreatedAt.IsZero() {
			t.Fatal("CreatedAt missing")
		}
	}
	if len(got) != 2 || got[FamilySummary] != 1 || got[FamilyOther] != 1 {
		t.Fatalf("processing families = %v", got)
	}
}
