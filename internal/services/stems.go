package services

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MM201: "Split into stems". One Demucs run returns every stem it computed as
// a ZIP, instead of keeping one half of a vocal split and deleting the other.
//
//   - 2 stems: the configured model (AI_DEMUCS_MODEL, default htdemucs) with
//     --two-stems=vocals -> vocals + instrumental (Demucs' no_vocals.wav).
//   - 4 stems: the same model without --two-stems -> vocals, drums, bass and
//     other. htdemucs computes these four sources for every run anyway, so it
//     costs the GPU the same as two.
//   - 6 stems: the six-source model (AI_DEMUCS_6S_MODEL, default htdemucs_6s)
//     -> vocals, drums, bass, guitar, piano and other. Accepted only while
//     AI_DEMUCS_6S_ENABLED=true (default false): its makers call it
//     experimental, piano especially.
//
// Each stem is encoded in the format ResolveStemFormat gave the job (the
// job's output name carries it inside the ZIP) and zipped flat. The job
// spends one AI allowance whatever the count (quota_metric.go).

// AIAudioOpSplitStems is the one new operation (decision 2). isolate_vocals and
// remove_vocals stay as they are.
const AIAudioOpSplitStems = "split_stems"

// Valid stem counts.
const (
	StemsTwo  = 2
	StemsFour = 4
	StemsSix  = 6
)

// GPU scheduler kinds for a stem split. 2 and 4 stems run the same model and
// weights as the vocal jobs, so they share the demucs kind (and its burst
// profile). The six-source model has its own kind: its weights are not in the
// rented machines' audio image, so internal/burst/profiles.go keeps it a Never
// row until that image copies them (decision 8).
const (
	aiGPUKeyDemucs6S = "demucs[6s]"
)

// stemEntry is one Demucs output file and the name it gets in the ZIP.
type stemEntry struct {
	file string // Demucs' file name (drums.wav)
	name string // the stem name in the ZIP (drums)
}

// stemSets is what each count returns, in ZIP order (vocals first, other last).
var stemSets = map[int][]stemEntry{
	StemsTwo: {{AIAudioDemucsTrackVocals, "vocals"}, {AIAudioDemucsTrackNoVox, "instrumental"}},
	StemsFour: {{AIAudioDemucsTrackVocals, "vocals"}, {"drums.wav", "drums"}, {"bass.wav", "bass"},
		{"other.wav", "other"}},
	StemsSix: {{AIAudioDemucsTrackVocals, "vocals"}, {"drums.wav", "drums"}, {"bass.wav", "bass"},
		{"guitar.wav", "guitar"}, {"piano.wav", "piano"}, {"other.wav", "other"}},
}

// StemNames returns the stem names a count produces, in ZIP order (nil for an
// unknown count).
func StemNames(stems int) []string {
	set := stemSets[stems]
	if set == nil {
		return nil
	}
	out := make([]string, len(set))
	for i, e := range set {
		out[i] = e.name
	}
	return out
}

// ParseStemCount reads options.ai.stems (a JSON number, or a numeric string
// from a hand-written deep link). ok is false for anything that is not 2, 4
// or 6; present is false when the field is missing.
func ParseStemCount(raw interface{}) (stems int, present, ok bool) {
	switch v := raw.(type) {
	case nil:
		return 0, false, false
	case float64:
		if v != math.Trunc(v) {
			return 0, true, false
		}
		stems = int(v)
	case int:
		stems = v
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, true, false
		}
		stems = n
	default:
		return 0, true, false
	}
	_, known := stemSets[stems]
	return stems, true, known
}

// StemCountError is the reason a split_stems request is refused before any
// allowance is spent or GPU is asked for, or "" when the count can run. six is
// the AI_DEMUCS_6S_ENABLED switch.
func StemCountError(raw interface{}, six bool) string {
	stems, present, ok := ParseStemCount(raw)
	switch {
	case !present:
		return "split_stems needs ai.stems: 2, 4 or 6"
	case !ok:
		return fmt.Sprintf("unsupported stem count %v: use 2, 4 or 6", raw)
	case stems == StemsSix && !six:
		return "six stems are not available yet: use 2 or 4"
	}
	return ""
}

// StemGPUKind is the scheduler kind a stem count runs under (see
// aiGPUKeyDemucs6S).
func StemGPUKind(stems int) string {
	if stems == StemsSix {
		return aiGPUKeyDemucs6S
	}
	return aiGPUKeyDemucs
}

// demucsModel is the configured default model (AI_DEMUCS_MODEL).
func (a *AIService) demucsModel() string {
	if a.cfg != nil && strings.TrimSpace(a.cfg.DemucsModel) != "" {
		return strings.TrimSpace(a.cfg.DemucsModel)
	}
	return "htdemucs"
}

// demucs6SModel is the configured six-source model (AI_DEMUCS_6S_MODEL).
func (a *AIService) demucs6SModel() string {
	if a.cfg != nil && strings.TrimSpace(a.cfg.Demucs6SModel) != "" {
		return strings.TrimSpace(a.cfg.Demucs6SModel)
	}
	return "htdemucs_6s"
}

// SplitStemsArgs is the Demucs argv for a stem count (after the binary). Pure,
// so the tests pin the exact flags.
func SplitStemsArgs(model string, stems int, workDir, inputPath string) []string {
	args := []string{"-n", model}
	if stems == StemsTwo {
		args = append(args, "--two-stems=vocals")
	}
	// The hybrid transformer models accept segments up to 7.8 s; 7 is what
	// the vocal jobs have always used.
	return append(args, "--segment", "7", "-o", workDir, inputPath)
}

// SplitStems runs one Demucs pass and writes a ZIP of every stem the count
// returns to outputPath. format is the stem format (no dot) ResolveStemFormat
// or the visitor chose; base names the files inside the ZIP
// (<base>_vocals.<format>, ...).
func (a *AIService) SplitStems(ctx context.Context, jobID, inputPath, outputPath, format, base string, stems int) error {
	set := stemSets[stems]
	if set == nil {
		return fmt.Errorf("unsupported stem count %d: use 2, 4 or 6", stems)
	}
	model := a.demucsModel()
	if stems == StemsSix {
		if a.cfg == nil || !a.cfg.Demucs6SEnabled {
			return fmt.Errorf("six stems are not available yet: use 2 or 4")
		}
		model = a.demucs6SModel()
	}
	format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	if IsAutoFormat(format) {
		format = "mp3"
	}
	if strings.TrimSpace(base) == "" {
		base = "song"
	}

	a.sendProgress(jobID, 10)
	workDir, err := os.MkdirTemp(a.cfg.TempDir, "ai_demucs_")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(workDir)
	sepDir := filepath.Join(workDir, "separated")

	a.sendProgress(jobID, 20)
	kind := StemGPUKind(stems)
	if err := a.withToolGPUKind(ctx, jobID, aiGPUKeyDemucs, kind, a.cfg.AICUDAGPU, a.jobManager.GPUPriorityOf(jobID), func(card int) error {
		return a.exec(ctx, "demucs", cudaEnv(card), a.cfg.DemucsBin, SplitStemsArgs(model, stems, sepDir, inputPath)...)
	}); err != nil {
		return err
	}

	a.sendProgress(jobID, 70)
	encDir := filepath.Join(workDir, "stems")
	if err := os.MkdirAll(encDir, 0o755); err != nil {
		return err
	}
	paths := make([]string, 0, len(set))
	for i, e := range set {
		src, err := findFileByName(sepDir, e.file)
		if err != nil {
			return err
		}
		dst := filepath.Join(encDir, fmt.Sprintf("%s_%s.%s", base, e.name, format))
		args := []string{"-y", "-i", src}
		args = append(args, StemEncoderArgs(dst)...)
		args = append(args, dst)
		if err := a.exec(ctx, "ffmpeg encode stem", nil, "ffmpeg", args...); err != nil {
			return err
		}
		paths = append(paths, dst)
		a.sendProgress(jobID, 70+(20*(i+1))/len(set))
	}

	if err := zipFiles(outputPath, paths); err != nil {
		return fmt.Errorf("zip stems: %w", err)
	}
	a.sendProgress(jobID, 95)
	return nil
}

// StemBaseName is the visitor's file name without its extension, made safe
// for a ZIP entry ("My Song.mp3" -> "My Song"); "song" when nothing is left.
func StemBaseName(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	base = strings.NewReplacer("/", "_", "\\", "_", "\x00", "", "\n", "_", "\r", "_", ":", "_").Replace(base)
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return "song"
	}
	return base
}
