package services

import (
	"archive/zip"
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// MM201 acceptance 2, with the fake runner from ai_tools_gpu_test.go: one
// Demucs run per split, under one GPU slot; two stems uses the two-stem flag
// and zips two files; four runs without it and zips four; six runs the
// six-source model and zips six. Every stem is encoded in the job's format.
func TestSplitStems_OneRunZipsEveryStem(t *testing.T) {
	cases := []struct {
		stems    int
		model    string
		twoFlag  bool
		gpuKind  string
		wantZips []string
	}{
		{StemsTwo, "htdemucs", true, "demucs", []string{"Song_instrumental.mp3", "Song_vocals.mp3"}},
		{StemsFour, "htdemucs", false, "demucs", []string{"Song_bass.mp3", "Song_drums.mp3", "Song_other.mp3", "Song_vocals.mp3"}},
		{StemsSix, "htdemucs_6s", false, "demucs[6s]", []string{"Song_bass.mp3", "Song_drums.mp3", "Song_guitar.mp3",
			"Song_other.mp3", "Song_piano.mp3", "Song_vocals.mp3"}},
	}
	for _, tc := range cases {
		t.Run(strings.Repeat("I", tc.stems), func(t *testing.T) {
			a, rec := newAITestService(t, 3, 0, 0)
			a.cfg.Demucs6SEnabled = true
			out := filepath.Join(t.TempDir(), "converted.zip")
			if err := a.SplitStems(context.Background(), "job", "/in/Song.mp3", out, "mp3", "Song", tc.stems); err != nil {
				t.Fatalf("SplitStems(%d): %v", tc.stems, err)
			}
			run := rec.gpuRun(t) // exactly one slot and one Demucs run under it
			if run.name != "demucs" || run.label != "demucs" {
				t.Fatalf("GPU run = %q %q, want demucs", run.label, run.name)
			}
			if got := argAfter(run.args, "-n"); got != tc.model {
				t.Errorf("model = %q, want %q", got, tc.model)
			}
			if got := containsArg(run.args, "--two-stems=vocals"); got != tc.twoFlag {
				t.Errorf("--two-stems=vocals present = %v, want %v (args %v)", got, tc.twoFlag, run.args)
			}
			if argAfter(run.args, "--segment") != "7" {
				t.Errorf("segment = %q, want 7", argAfter(run.args, "--segment"))
			}
			if got := rec.reqs[0].Kind; got != tc.gpuKind {
				t.Errorf("scheduler kind = %q, want %q", got, tc.gpuKind)
			}
			if v, ok := envValue(run.env, "CUDA_VISIBLE_DEVICES"); !ok || v != "3" {
				t.Errorf("CUDA_VISIBLE_DEVICES = %q, want the AI_CUDA_GPU card 3", v)
			}
			encodes := 0
			for _, r := range rec.runs {
				if r.label == "ffmpeg encode stem" {
					encodes++
					if got := argAfter(r.args, "-b:a"); got != "320k" {
						t.Errorf("stem bitrate = %q, want 320k", got)
					}
				}
			}
			if encodes != tc.stems {
				t.Errorf("%d stems encoded, want %d", encodes, tc.stems)
			}
			if got := zipNames(t, out); !reflect.DeepEqual(got, tc.wantZips) {
				t.Errorf("zip = %v, want %v", got, tc.wantZips)
			}
		})
	}
}

// Six stems is refused while AI_DEMUCS_6S_ENABLED is off, and an unknown count
// always, before any GPU slot or subprocess.
func TestSplitStems_RefusedBeforeTheGPU(t *testing.T) {
	for _, tc := range []struct {
		stems int
		six   bool
		want  string
	}{
		{StemsSix, false, "six stems are not available"},
		{3, true, "unsupported stem count 3"},
		{0, true, "unsupported stem count 0"},
		{5, true, "unsupported stem count 5"},
	} {
		a, rec := newAITestService(t, 0, 0, 0)
		a.cfg.Demucs6SEnabled = tc.six
		err := a.SplitStems(context.Background(), "job", "/in.wav", filepath.Join(t.TempDir(), "o.zip"), "flac", "x", tc.stems)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("stems=%d six=%v: err %v, want %q", tc.stems, tc.six, err, tc.want)
		}
		if len(rec.reqs) != 0 || len(rec.runs) != 0 {
			t.Errorf("stems=%d six=%v reached the GPU: slots %d runs %d", tc.stems, tc.six, len(rec.reqs), len(rec.runs))
		}
	}
}

// The model names are configuration (decision 5): AI_DEMUCS_MODEL drives the
// vocal jobs and the 2/4 split, AI_DEMUCS_6S_MODEL the six-stem split.
func TestSplitStems_ModelNamesComeFromConfig(t *testing.T) {
	a, rec := newAITestService(t, 0, 0, 0)
	a.cfg.DemucsModel, a.cfg.Demucs6SModel, a.cfg.Demucs6SEnabled = "htdemucs_ft", "htdemucs_6s_next", true
	if err := a.SplitStems(context.Background(), "job", "/in.wav", filepath.Join(t.TempDir(), "a.zip"), "flac", "x", StemsFour); err != nil {
		t.Fatal(err)
	}
	if err := a.SplitStems(context.Background(), "job", "/in.wav", filepath.Join(t.TempDir(), "b.zip"), "flac", "x", StemsSix); err != nil {
		t.Fatal(err)
	}
	if err := a.SeparateVocals(context.Background(), "job", "/in.wav", filepath.Join(t.TempDir(), "c.flac"), AIAudioOpIsolateVocals); err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, r := range rec.runs {
		if r.label == "demucs" {
			models = append(models, argAfter(r.args, "-n"))
		}
	}
	if want := []string{"htdemucs_ft", "htdemucs_6s_next", "htdemucs_ft"}; !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %v, want %v", models, want)
	}
}

// The ZIP's stems follow the format the job resolved (MM81): FLAC for a
// lossless source, the source's own lossy format otherwise.
func TestSplitStems_StemsUseTheJobFormat(t *testing.T) {
	for _, format := range []string{"flac", "m4a", "ogg", ".opus"} {
		a, _ := newAITestService(t, 0, 0, 0)
		out := filepath.Join(t.TempDir(), "s.zip")
		if err := a.SplitStems(context.Background(), "job", "/in.wav", out, format, "Track", StemsTwo); err != nil {
			t.Fatal(err)
		}
		want := strings.TrimPrefix(format, ".")
		for _, n := range zipNames(t, out) {
			if filepath.Ext(n) != "."+want {
				t.Errorf("format %s: entry %s", format, n)
			}
		}
	}
}

func TestParseStemCountAndError(t *testing.T) {
	for _, tc := range []struct {
		raw              interface{}
		stems            int
		present, ok      bool
		errOff, errOnSix string
	}{
		{float64(2), 2, true, true, "", ""},
		{float64(4), 4, true, true, "", ""},
		{"4", 4, true, true, "", ""},
		{float64(6), 6, true, true, "six stems are not available yet: use 2 or 4", ""},
		{nil, 0, false, false, "split_stems needs ai.stems: 2, 4 or 6", "split_stems needs ai.stems: 2, 4 or 6"},
		{float64(3), 3, true, false, "unsupported stem count 3: use 2, 4 or 6", "unsupported stem count 3: use 2, 4 or 6"},
		{float64(4.5), 0, true, false, "unsupported stem count 4.5: use 2, 4 or 6", "unsupported stem count 4.5: use 2, 4 or 6"},
		{"four", 0, true, false, "unsupported stem count four: use 2, 4 or 6", "unsupported stem count four: use 2, 4 or 6"},
		{true, 0, true, false, "unsupported stem count true: use 2, 4 or 6", "unsupported stem count true: use 2, 4 or 6"},
	} {
		stems, present, ok := ParseStemCount(tc.raw)
		if stems != tc.stems || present != tc.present || ok != tc.ok {
			t.Errorf("ParseStemCount(%v) = %d %v %v, want %d %v %v", tc.raw, stems, present, ok, tc.stems, tc.present, tc.ok)
		}
		if got := StemCountError(tc.raw, false); got != tc.errOff {
			t.Errorf("StemCountError(%v, off) = %q, want %q", tc.raw, got, tc.errOff)
		}
		if got := StemCountError(tc.raw, true); got != tc.errOnSix {
			t.Errorf("StemCountError(%v, on) = %q, want %q", tc.raw, got, tc.errOnSix)
		}
	}
}

func TestStemNamesAndBaseName(t *testing.T) {
	if got := StemNames(StemsFour); !reflect.DeepEqual(got, []string{"vocals", "drums", "bass", "other"}) {
		t.Errorf("four = %v", got)
	}
	if got := StemNames(StemsSix); !reflect.DeepEqual(got, []string{"vocals", "drums", "bass", "guitar", "piano", "other"}) {
		t.Errorf("six = %v", got)
	}
	if StemNames(3) != nil {
		t.Error("an unknown count has no stems")
	}
	for in, want := range map[string]string{
		"My Song.mp3": "My Song", "/tmp/a/b.flac": "b", ".mp3": "song", "": "song", "x:y.wav": "x_y",
	} {
		if got := StemBaseName(in); got != want {
			t.Errorf("StemBaseName(%q) = %q, want %q", in, got, want)
		}
	}
	if !IsStemOperation(AIAudioOpSplitStems) {
		t.Error("split_stems must follow the stem format rules")
	}
	if err := validateAIAudioOptions(nil); err != nil {
		t.Fatal(err)
	}
}

func zipNames(t *testing.T, path string) []string {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		if strings.Contains(f.Name, "/") {
			t.Errorf("zip entry %q has a directory", f.Name)
		}
		names = append(names, f.Name)
	}
	sort.Strings(names)
	return names
}
