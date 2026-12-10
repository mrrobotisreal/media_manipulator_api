package services

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/burst"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

// fakeWhisperRun records one whisper-ctranslate2 invocation and answers with
// the JSON a real run would have written to --output_dir (MM200: no Whisper,
// pyannote or GPU on the test machine).
type fakeWhisperRun struct {
	bin  string
	env  []string
	args []string
}

func installFakeWhisper(t *testing.T, payload string) *fakeWhisperRun {
	t.Helper()
	rec := &fakeWhisperRun{}
	prev := whisperCommandRunner
	t.Cleanup(func() { whisperCommandRunner = prev })
	whisperCommandRunner = func(_ context.Context, bin string, extraEnv []string, args ...string) (string, string, error) {
		rec.bin, rec.env, rec.args = bin, append([]string(nil), extraEnv...), append([]string(nil), args...)
		outDir := ""
		for i, a := range args {
			if a == "--output_dir" && i+1 < len(args) {
				outDir = args[i+1]
			}
		}
		base := strings.TrimSuffix(filepath.Base(args[0]), filepath.Ext(args[0]))
		return "", "", os.WriteFile(filepath.Join(outDir, base+".json"), []byte(payload), 0o644)
	}
	return rec
}

// fakeExecutable writes an executable stub (never run: the runner is fake);
// ResolveWhisperCT2Bin and resolveWhisperRunBin only check that it exists.
func fakeExecutable(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func argValue(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

const twoSpeakerWhisperJSON = `{"text":"Hi there. Hello. How are you? Fine.","language":"en","segments":[
{"start":0,"end":1.2,"text":" Hi there.","speaker":"SPEAKER_01","words":[{"start":0,"end":0.4,"word":" Hi","probability":0.9},{"start":0.4,"end":1.2,"word":" there.","probability":0.8}]},
{"start":1.3,"end":2,"text":" Hello.","speaker":"SPEAKER_00","words":[{"start":1.3,"end":2,"word":" Hello.","probability":0.95}]},
{"start":2.1,"end":3,"text":" How are you?","speaker":"SPEAKER_00"},
{"start":3.2,"end":4,"text":" Fine.","speaker":"SPEAKER_01"}]}`

func speakersService(enabled bool, bin string) *TranscriptionService {
	return &TranscriptionService{cfg: &config.Config{TranscribeSpeakersEnabled: enabled, TranscribeSpeakersBin: bin}}
}

// MM200 acceptance 2: the speaker arguments are on the command only when the
// visitor's option AND TRANSCRIBE_SPEAKERS_ENABLED are both on; otherwise the
// command is exactly the pre-MM200 one (the main Whisper binary, no extra env).
func TestTranscribeSpeakerArgsOnlyWhenOptionAndSwitchAreOn(t *testing.T) {
	t.Setenv("WHISPER_CT2_BIN", fakeExecutable(t, "whisper-ctranslate2"))
	t.Setenv("WHISPER_CT2_OUTPUT_DIR", t.TempDir())
	t.Setenv("TRANSCRIBE_SPEAKERS_HF_TOKEN", "")
	speakersBin := fakeExecutable(t, "whisper-ctranslate2-speakers")
	audio := filepath.Join(t.TempDir(), "transcribe_audio.wav")

	cases := []struct {
		name     string
		switchOn bool
		option   bool
		want     bool
	}{
		{"option off, switch off", false, false, false},
		{"option on, switch off", false, true, false},
		{"option off, switch on", true, false, false},
		{"option on, switch on", true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := installFakeWhisper(t, twoSpeakerWhisperJSON)
			s := speakersService(tc.switchOn, speakersBin)
			cfg := s.whisperConfigFor(TranscribeOptions{Format: "srt", Speakers: tc.option, SpeakerCount: 3}, transcribeFormatSRT)
			idx := 1
			cfg.DeviceIndex = &idx
			if _, err := callWhisperCT2(context.Background(), cfg, audio, ""); err != nil {
				t.Fatal(err)
			}
			_, hasToken := argValue(rec.args, "--hf_token")
			num, hasNum := argValue(rec.args, "--speaker_num")
			if hasToken != tc.want || hasNum != tc.want {
				t.Fatalf("speaker args present = %v/%v, want %v: %q", hasToken, hasNum, tc.want, rec.args)
			}
			if !tc.want {
				if rec.bin == speakersBin || len(rec.env) != 0 {
					t.Fatalf("a run without speakers must use the main binary and no extra env: bin %q env %q", rec.bin, rec.env)
				}
				if dev, _ := argValue(rec.args, "--device_index"); dev != "1" {
					t.Fatalf("device index %q, want the scheduler's 1", dev)
				}
				return
			}
			if rec.bin != speakersBin {
				t.Errorf("speakers run used %q, want TRANSCRIBE_SPEAKERS_BIN %q", rec.bin, speakersBin)
			}
			if num != "3" {
				t.Errorf("--speaker_num %q, want 3", num)
			}
			if tok, _ := argValue(rec.args, "--hf_token"); strings.HasPrefix(tok, "hf_") {
				t.Errorf("a real token must never be on the command line, got %q", tok)
			}
			if dev, _ := argValue(rec.args, "--device_index"); dev != "0" {
				t.Errorf("speakers run --device_index %q, want 0 (the one visible card)", dev)
			}
			env := strings.Join(rec.env, " ")
			for _, want := range []string{"PYANNOTE_METRICS_ENABLED=false", "CUDA_VISIBLE_DEVICES=1"} {
				if !strings.Contains(env, want) {
					t.Errorf("speakers env lacks %s: %q", want, rec.env)
				}
			}
			if strings.Contains(env, "HF_TOKEN=") {
				t.Errorf("no token variable set, so none may be passed: %q", rec.env)
			}
		})
	}
}

// "Automatic" is --speaker_num 0 (pyannote reads 0 as "not given"); an out of
// range count falls back to automatic rather than reaching the program.
func TestTranscribeSpeakerCountAutomaticAndBounds(t *testing.T) {
	s := speakersService(true, "/x")
	for in, want := range map[int]int{0: 0, 2: 2, 8: 8, 1: 0, 9: 0, -3: 0} {
		cfg := s.whisperConfigFor(TranscribeOptions{Speakers: true, SpeakerCount: in}, transcribeFormatVTT)
		if cfg.SpeakerCount != want {
			t.Errorf("count %d -> %d, want %d", in, cfg.SpeakerCount, want)
		}
		got := strings.Join(whisperCT2Args(cfg, "/a.wav", "/o"), " ")
		if !strings.Contains(got, "--speaker_num "+itoa(want)+" ") {
			t.Errorf("count %d: args %q", in, got)
		}
	}
	for _, n := range []int{0, 2, 5, 8} {
		if !ValidTranscribeSpeakerCount(n) {
			t.Errorf("%d must be valid", n)
		}
	}
	for _, n := range []int{-1, 1, 9, 20} {
		if ValidTranscribeSpeakerCount(n) {
			t.Errorf("%d must be invalid", n)
		}
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// The token, when Mitch sets TRANSCRIBE_SPEAKERS_HF_TOKEN, reaches the
// process as HF_TOKEN in its environment and never as an argument.
func TestTranscribeSpeakersTokenOnlyInEnvironment(t *testing.T) {
	t.Setenv("TRANSCRIBE_SPEAKERS_HF_TOKEN", "hf_example_not_a_real_token")
	cfg := WhisperCT2Config{Model: "medium", Speakers: true}
	if strings.Contains(strings.Join(whisperCT2Args(cfg, "/a.wav", "/o"), " "), "hf_example") {
		t.Fatal("token on the command line")
	}
	if env := strings.Join(whisperSpeakersEnv(cfg), " "); !strings.Contains(env, "HF_TOKEN=hf_example_not_a_real_token") {
		t.Fatalf("token missing from the environment: %q", env)
	}
	if env := whisperSpeakersEnv(WhisperCT2Config{Model: "medium"}); env != nil {
		t.Fatalf("a run without speakers gets no extra env, got %q", env)
	}
}

// A speakers run never falls back to the main Whisper venv (it has no
// pyannote.audio): a missing TRANSCRIBE_SPEAKERS_BIN is a clear error.
func TestTranscribeSpeakersBinMustExist(t *testing.T) {
	_, err := resolveWhisperRunBin(WhisperCT2Config{Speakers: true, SpeakersBin: filepath.Join(t.TempDir(), "missing")})
	if err == nil || !strings.Contains(err.Error(), "TRANSCRIBE_SPEAKERS_BIN") {
		t.Fatalf("want a TRANSCRIBE_SPEAKERS_BIN error, got %v", err)
	}
}

// Raw labels become "Speaker 1", "Speaker 2" in order of first speech, and
// an unlabelled line takes its neighbour's speaker.
func TestLabelSpeakersOrderOfFirstAppearance(t *testing.T) {
	segs := []whisperSegment{
		{Start: 4, Text: "d", Speaker: "SPEAKER_00"},
		{Start: 0, Text: "a", Speaker: ""},
		{Start: 1, Text: "b", Speaker: "SPEAKER_02"},
		{Start: 2, Text: "c", Speaker: ""},
		{Start: 3, Text: "e", Speaker: "SPEAKER_00"},
	}
	if n := labelSpeakers(segs); n != 2 {
		t.Fatalf("count %d, want 2", n)
	}
	want := []string{"Speaker 2", "Speaker 1", "Speaker 1", "Speaker 1", "Speaker 2"}
	for i, w := range want {
		if segs[i].Speaker != w {
			t.Errorf("segment %d (%s): %q, want %q", i, segs[i].Text, segs[i].Speaker, w)
		}
	}
	none := []whisperSegment{{Start: 0, Text: "x"}}
	if n := labelSpeakers(none); n != 0 || none[0].Speaker != "" {
		t.Fatalf("no labels: n=%d speaker=%q", n, none[0].Speaker)
	}
}

func labelledFixture(t *testing.T) ([]whisperSegment, *TranscribeResult) {
	t.Helper()
	resp, err := parseWhisperCT2Response([]byte(twoSpeakerWhisperJSON))
	if err != nil {
		t.Fatal(err)
	}
	labelSpeakers(resp.Segments)
	return resp.Segments, &TranscribeResult{Language: "en", HasAudio: true, HasSpeech: true, TranscriptText: resp.Text, DurationSeconds: 4}
}

// MM200 decision 4, VTT: a voice tag on every cue.
func TestWriteVTTWithSpeakers(t *testing.T) {
	segs, res := labelledFixture(t)
	got := buildVTT(res, segs)
	for _, want := range []string{
		"00:00:00.000 --> 00:00:01.200\n<v Speaker 1>Hi there.\n",
		"00:00:01.300 --> 00:00:02.000\n<v Speaker 2>Hello.\n",
		"00:00:02.100 --> 00:00:03.000\n<v Speaker 2>How are you?\n",
		"00:00:03.200 --> 00:00:04.000\n<v Speaker 1>Fine.\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("VTT lacks %q:\n%s", want, got)
		}
	}
	if !strings.HasPrefix(got, "WEBVTT\n\n") {
		t.Errorf("VTT header: %q", got[:10])
	}
}

// MM200 decision 4, SRT: "Speaker N: " only where the speaker changes.
func TestWriteSRTWithSpeakers(t *testing.T) {
	segs, res := labelledFixture(t)
	got := buildSRT(res, segs)
	want := "1\n00:00:00,000 --> 00:00:01,200\nSpeaker 1: Hi there.\n\n" +
		"2\n00:00:01,300 --> 00:00:02,000\nSpeaker 2: Hello.\n\n" +
		"3\n00:00:02,100 --> 00:00:03,000\nHow are you?\n\n" +
		"4\n00:00:03,200 --> 00:00:04,000\nSpeaker 1: Fine.\n\n"
	if got != want {
		t.Fatalf("SRT:\n%s\nwant:\n%s", got, want)
	}
}

// MM200 decision 4, TXT: one paragraph per turn, "Speaker N: " at each change.
func TestWriteTXTWithSpeakers(t *testing.T) {
	segs, res := labelledFixture(t)
	out := filepath.Join(t.TempDir(), "t.txt")
	if err := writeTranscriptOutput(out, transcribeFormatTXT, res, segs); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	want := "Speaker 1: Hi there.\n\nSpeaker 2: Hello. How are you?\n\nSpeaker 1: Fine.\n"
	if string(b) != want {
		t.Fatalf("TXT:\n%q\nwant\n%q", string(b), want)
	}
}

// MM200 decisions 4 and 5, JSON: speaker on each segment, and (with word
// timings) words that carry their line's speaker.
func TestWriteJSONWithSpeakersAndWords(t *testing.T) {
	segs, res := labelledFixture(t)
	out := filepath.Join(t.TempDir(), "t.json")
	if err := writeTranscriptOutput(out, transcribeFormatJSON, res, segs); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	var doc struct {
		Segments []struct {
			Speaker string `json:"speaker"`
			Text    string `json:"text"`
			Words   []struct {
				Word    string  `json:"word"`
				Start   float64 `json:"start"`
				Speaker string  `json:"speaker"`
			} `json:"words"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Segments) != 4 {
		t.Fatalf("segments: %d", len(doc.Segments))
	}
	wantSpk := []string{"Speaker 1", "Speaker 2", "Speaker 2", "Speaker 1"}
	for i, w := range wantSpk {
		if doc.Segments[i].Speaker != w {
			t.Errorf("segment %d speaker %q, want %q", i, doc.Segments[i].Speaker, w)
		}
	}
	if len(doc.Segments[0].Words) != 2 || doc.Segments[0].Words[1].Word != " there." || doc.Segments[0].Words[1].Speaker != "Speaker 1" {
		t.Errorf("segment 0 words: %+v", doc.Segments[0].Words)
	}
	if len(doc.Segments[1].Words) != 1 || doc.Segments[1].Words[0].Speaker != "Speaker 2" {
		t.Errorf("segment 1 words: %+v", doc.Segments[1].Words)
	}
	if doc.Segments[2].Words != nil {
		t.Errorf("a segment without word timings has no words key: %+v", doc.Segments[2].Words)
	}
}

// Without speakers or word timings the four files are byte-identical to the
// pre-MM200 writers: no voice tag, no prefix, no speaker or words key.
func TestWritersUnchangedWithoutSpeakers(t *testing.T) {
	resp, err := parseWhisperCT2Response([]byte(`{"text":"One. Two.","language":"en","segments":[{"start":0,"end":1,"text":" One."},{"start":1,"end":2,"text":" Two."}]}`))
	if err != nil {
		t.Fatal(err)
	}
	res := &TranscribeResult{Language: "en", HasAudio: true, HasSpeech: true, TranscriptText: resp.Text}
	if got := buildVTT(res, resp.Segments); got != "WEBVTT\n\n1\n00:00:00.000 --> 00:00:01.000\nOne.\n\n2\n00:00:01.000 --> 00:00:02.000\nTwo.\n\n" {
		t.Errorf("VTT changed: %q", got)
	}
	if got := buildSRT(res, resp.Segments); got != "1\n00:00:00,000 --> 00:00:01,000\nOne.\n\n2\n00:00:01,000 --> 00:00:02,000\nTwo.\n\n" {
		t.Errorf("SRT changed: %q", got)
	}
	dir := t.TempDir()
	if err := writeTranscriptOutput(filepath.Join(dir, "t.txt"), transcribeFormatTXT, res, resp.Segments); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "t.txt")); string(b) != "One. Two.\n" {
		t.Errorf("TXT changed: %q", b)
	}
	if err := writeTranscriptOutput(filepath.Join(dir, "t.json"), transcribeFormatJSON, res, resp.Segments); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "t.json"))
	if strings.Contains(string(b), `"speaker"`) || strings.Contains(string(b), `"words"`) {
		t.Errorf("JSON gained keys: %s", b)
	}
}

// Word timings are requested only for the JSON file (decision 5): the other
// formats never show them, so they never pay for them.
func TestWordTimingsOnlyForJSON(t *testing.T) {
	s := speakersService(false, "")
	for format, want := range map[string]bool{transcribeFormatJSON: true, transcribeFormatVTT: false, transcribeFormatSRT: false, transcribeFormatTXT: false} {
		if got := s.whisperConfigFor(TranscribeOptions{WordTimestamps: true}, format).WordTimestamps; got != want {
			t.Errorf("%s: word timestamps %v, want %v", format, got, want)
		}
	}
}

// MM200 decision 7: a speakers job asks the scheduler under its own Kind,
// whose profile row is Never, so it is never offered to a rented machine;
// a plain transcription keeps "whisper-ct2".
func TestTranscribeSpeakersJobIsNeverRoutedToARentedMachine(t *testing.T) {
	plain := resolveTranscribeGPURequest(WhisperCT2Config{Model: "medium", ComputeType: "float16"})
	if plain.Kind != "whisper-ct2" {
		t.Fatalf("plain kind %q", plain.Kind)
	}
	spk := resolveTranscribeGPURequest(WhisperCT2Config{Model: "medium", ComputeType: "float16", Speakers: true})
	if spk.Kind != whisperSpeakersGPUKind {
		t.Fatalf("speakers kind %q, want %q", spk.Kind, whisperSpeakersGPUKind)
	}
	if spk.VRAMRequiredMiB != plain.VRAMRequiredMiB+speakerDiarizationVRAMMiB {
		t.Errorf("speakers VRAM %d, want %d", spk.VRAMRequiredMiB, plain.VRAMRequiredMiB+speakerDiarizationVRAMMiB)
	}
	if burst.Burstable(spk.Kind) {
		t.Fatalf("%s must never burst", spk.Kind)
	}
	if !burst.Burstable(plain.Kind) {
		t.Fatalf("plain transcription must stay burstable")
	}
	// The planner refuses it even with every workload listed.
	cfg := burstTestCfg()
	cfg.Workloads = append(cfg.Workloads, "whisper-ct2", spk.Kind)
	p, l, _, ls, _ := unitPlanner(cfg)
	v := okView(1)
	v.Kind = spk.Kind
	v.Burst.Workload = spk.Kind
	if p.Consider(v) {
		t.Fatal("planner accepted a speakers job")
	}
	if l.launchCount() != 0 || !ls.has(DeclineNever) {
		t.Fatalf("want a %s decline and no launch (launches %d)", DeclineNever, l.launchCount())
	}
}

// The result the viewer reads carries the speaker per segment and the count.
func TestTranscribeResultCarriesSpeakers(t *testing.T) {
	segs, _ := labelledFixture(t)
	dtos := buildSegmentDTOs(segs)
	if len(dtos) != 4 || dtos[0].Speaker != "Speaker 1" || dtos[1].Speaker != "Speaker 2" {
		t.Fatalf("dtos: %+v", dtos)
	}
	if dtos[0].Words[0].Speaker != "Speaker 1" {
		t.Errorf("word speaker: %+v", dtos[0].Words[0])
	}
	b, _ := json.Marshal(TranscribeSegmentDTO{ID: 1, Start: 1, End: 2, Text: "x"})
	if strings.Contains(string(b), "speaker") {
		t.Errorf("a segment without a speaker serialises without the key: %s", b)
	}
}
