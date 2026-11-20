package services

import (
	"sync"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

type recNotifier struct {
	mu    sync.Mutex
	calls []string
	last  models.JobFinished
}

func (n *recNotifier) AIJobFinished(j models.JobFinished) {
	n.mu.Lock()
	n.calls = append(n.calls, j.UserID+"/"+j.JobID)
	n.last = j
	n.mu.Unlock()
}

func (n *recNotifier) count() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.calls) }

// finishedJob creates a job that ran `ran`, with an AI tool and an owner, then
// completes it.
func finishedJob(t *testing.T, jm *JobManager, ran time.Duration, owner JobOwner, tool string, finish bool) string {
	t.Helper()
	job := jm.CreateJob(models.OriginalFileInfo{Name: "x.png"}, map[string]interface{}{})
	jm.mu.Lock()
	jm.jobs[job.ID].CreatedAt = time.Now().UTC().Add(-ran)
	jm.mu.Unlock()
	jm.rememberJobOwner(job.ID, owner, JobFacts{Tool: tool})
	if finish {
		if err := jm.UpdateJobStatus(job.ID, models.StatusCompleted); err != nil {
			t.Fatal(err)
		}
	}
	return job.ID
}

var signedIn = JobOwner{UserID: "user-1", Tier: "free"}

func TestNotifyLongUnwatchedAIJobOnce(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	id := finishedJob(t, jm, 3*time.Minute, signedIn, "video_restore", true)
	if n.count() != 1 {
		t.Fatalf("notified %d times, want 1", n.count())
	}
	// Later transitions of the same terminal job (SetResultMetadata etc.) must not re-notify.
	_ = jm.UpdateJobStatus(id, models.StatusCompleted)
	jm.recordTransition(id)
	if n.count() != 1 {
		t.Errorf("re-notified: %d", n.count())
	}
}

func TestNoNotifyWhenTabWasPolling(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	id := finishedJob(t, jm, 3*time.Minute, signedIn, "video_restore", false)
	jm.touchPollAt(id, time.Now().Add(-20*time.Second))
	_ = jm.UpdateJobStatus(id, models.StatusCompleted)
	if n.count() != 0 {
		t.Fatal("notified although a poll was 20 s old")
	}
	if _, ok := jm.LastJobPoll(id); !ok {
		t.Error("poll time not recorded")
	}
	// A poll older than the quiet window means the tab is gone.
	id2 := finishedJob(t, jm, 3*time.Minute, signedIn, "video_restore", false)
	jm.touchPollAt(id2, time.Now().Add(-90*time.Second))
	_ = jm.UpdateJobStatus(id2, models.StatusCompleted)
	if n.count() != 1 {
		t.Errorf("stale poll should notify: %d", n.count())
	}
}

func TestNoNotifyForShortNonAIOrAnonymousJobs(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	finishedJob(t, jm, 90*time.Second, signedIn, "video_restore", true)                // under 120 s
	finishedJob(t, jm, 5*time.Minute, signedIn, "convert", true)                       // not an AI tool
	finishedJob(t, jm, 5*time.Minute, JobOwner{SessionID: "s"}, "image_restore", true) // anonymous
	if n.count() != 0 {
		t.Fatalf("notified %d, want 0", n.count())
	}
}

func TestNotifyAIOptionsOnConvertJob(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	job := jm.CreateJob(models.OriginalFileInfo{Name: "a.wav"}, map[string]interface{}{
		"ai": map[string]interface{}{"enabled": true, "operation": "denoise"},
	})
	jm.mu.Lock()
	jm.jobs[job.ID].CreatedAt = time.Now().UTC().Add(-4 * time.Minute)
	jm.mu.Unlock()
	jm.SetJobOwner(job.ID, signedIn)
	_ = jm.UpdateJobStatus(job.ID, models.StatusFailed)
	if n.count() != 1 {
		t.Errorf("AI option job: notified %d", n.count())
	}
}

func TestNoNotifierIsInert(t *testing.T) {
	jm := NewJobManager()
	finishedJob(t, jm, 5*time.Minute, signedIn, "video_restore", true) // must not panic
}

// MA23: the notifier receives the tool id and the creator's correlation ids.
func TestNotifyCarriesToolAndIdentity(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	owner := JobOwner{UserID: "user-1", Tier: "free", VisitorID: "v-1", SessionID: "s-1"}
	id := finishedJob(t, jm, 3*time.Minute, owner, "ai_upscale", true)
	if n.last.Tool != "ai_upscale" || n.last.JobID != id || n.last.VisitorID != "v-1" || n.last.SessionID != "s-1" || n.last.Failed {
		t.Errorf("notified with %+v", n.last)
	}
}

// MA56: a long, unwatched Aperture heal notifies like the other AI tools; a
// short one, or a photo export (an everyday job), does not.
func TestNotifyLongPhotoHeal(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	if !toolIsAI("photo_heal") || toolIsAI("photo_export") {
		t.Fatalf("toolIsAI: photo_heal=%v photo_export=%v", toolIsAI("photo_heal"), toolIsAI("photo_export"))
	}
	finishedJob(t, jm, 3*time.Minute, signedIn, "photo_heal", true)
	if n.count() != 1 || n.last.Tool != "photo_heal" {
		t.Fatalf("long heal: notified %d, tool %q", n.count(), n.last.Tool)
	}
	finishedJob(t, jm, 30*time.Second, signedIn, "photo_heal", true)
	finishedJob(t, jm, 5*time.Minute, signedIn, "photo_export", true)
	if n.count() != 1 {
		t.Fatalf("short heal or export notified: %d", n.count())
	}
}

// MA58: a long, unwatched Darkroom render notifies with PushOnly set (so the
// push notifier never falls back to email); AI jobs keep PushOnly false, and a
// short or watched render does not notify at all.
func TestNotifyLongStudioExportPushOnly(t *testing.T) {
	jm := NewJobManager()
	n := &recNotifier{}
	jm.SetJobFinishedNotifier(n)
	if toolIsAI("studio_export") || !toolIsPushOnly("studio_export") || toolIsPushOnly("photo_heal") {
		t.Fatal("studio_export must be push-only and not AI")
	}
	id := finishedJob(t, jm, 3*time.Minute, signedIn, "studio_export", true)
	if n.count() != 1 || n.last.Tool != "studio_export" || n.last.JobID != id || !n.last.PushOnly {
		t.Fatalf("long render: notified %d with %+v", n.count(), n.last)
	}
	finishedJob(t, jm, 30*time.Second, signedIn, "studio_export", true) // short
	watched := finishedJob(t, jm, 3*time.Minute, signedIn, "studio_export", false)
	jm.touchPollAt(watched, time.Now().Add(-10*time.Second))
	_ = jm.UpdateJobStatus(watched, models.StatusCompleted)
	finishedJob(t, jm, 5*time.Minute, JobOwner{SessionID: "s"}, "studio_export", true) // anonymous
	if n.count() != 1 {
		t.Fatalf("short, watched or anonymous render notified: %d", n.count())
	}
	// AI jobs are unchanged: never PushOnly.
	finishedJob(t, jm, 3*time.Minute, signedIn, "video_restore", true)
	if n.count() != 2 || n.last.PushOnly {
		t.Fatalf("AI job: count %d, PushOnly %v", n.count(), n.last.PushOnly)
	}
}
