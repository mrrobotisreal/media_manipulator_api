package services

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM191: every Darkroom derive operation reaches a mode its AI step accepts.
// "Split instrumental" used to pass its own name to SeparateVocals, which
// refused it, so every run failed. This walks models.StudioDeriveOperations,
// so a new operation fails here until it is given an AI step.
func TestStudioDeriveOperationsMapToAnAcceptedDemucsMode(t *testing.T) {
	// The stem SeparateVocals keeps for each Demucs operation; voice_clean
	// runs DeepFilterNet, not Demucs.
	wantStem := map[string]string{
		models.StudioDeriveSplitVocals:       AIAudioDemucsTrackVocals,
		models.StudioDeriveSplitInstrumental: AIAudioDemucsTrackNoVox,
	}
	if len(models.StudioDeriveOperations) != 3 {
		t.Fatalf("derive operations = %v; give a new one an AI step and a case here", models.StudioDeriveOperations)
	}
	for _, op := range models.StudioDeriveOperations {
		t.Run(op, func(t *testing.T) {
			mode, ok := StudioDeriveDemucsMode(op)
			if op == models.StudioDeriveVoiceClean {
				if ok {
					t.Fatalf("voice_clean runs DeepFilterNet, but maps to Demucs mode %q", mode)
				}
				return
			}
			stem, known := wantStem[op]
			if !known {
				t.Fatalf("derive operation %q has no AI step in this test", op)
			}
			if !ok {
				t.Fatalf("derive operation %q maps to no Demucs mode", op)
			}
			a, rec := newAITestService(t, 0, 0, 0)
			if err := a.SeparateVocals(context.Background(), "job", "/in.wav", filepath.Join(t.TempDir(), "out.wav"), mode); err != nil {
				t.Fatalf("SeparateVocals refused mode %q for %q: %v", mode, op, err)
			}
			var encoded string
			for _, run := range rec.runs {
				if run.label == "ffmpeg encode stem" {
					encoded = argAfter(run.args, "-i")
				}
			}
			if filepath.Base(encoded) != stem {
				t.Fatalf("%q kept %q, want %q", op, filepath.Base(encoded), stem)
			}
		})
	}
}

func TestStudioDeriveDemucsModeRefusesOtherNames(t *testing.T) {
	for _, op := range []string{"", models.StudioDeriveReverseProxy, AIAudioOpRemoveVocals, "split_stems"} {
		if mode, ok := StudioDeriveDemucsMode(op); ok {
			t.Errorf("StudioDeriveDemucsMode(%q) = %q, want no mode", op, mode)
		}
	}
}
