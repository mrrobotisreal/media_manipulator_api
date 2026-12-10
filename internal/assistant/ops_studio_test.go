package assistant

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// MM109: the embedded Darkroom op schema (a byte copy of the UI's
// lib/assistant/ops/schema/studio.json) validates apply_edits before streaming.

func TestStudioOpsSchemaAcceptsAndRefuses(t *testing.T) {
	v := NewOpsValidator()
	good := map[string]string{
		"look":        `[{"op":"apply_look","clipIds":"all","lookId":"cinematic","intensity":0.8}]`,
		"grade":       `[{"op":"grade","clipIds":["clipA"],"lumetri":{"temperature":20,"saturation":0.9}}]`,
		"lower third": `[{"op":"add_title","template":"lowerThird","lines":["Sam Lee","Designer"],"start":2,"duration":5,"style":{"fontFamily":"Montserrat","backgroundOpacity":0.6},"animateIn":"slideLeft","animateOut":"fade"}]`,
		"transition":  `[{"op":"set_transition","clipId":"clipB","type":"crossDissolve","durationSeconds":0.8}]`,
		"keyframes":   `[{"op":"set_keyframes","clipId":"clipA","property":"scale","keyframes":[{"t":0,"value":1,"ease":"easeBoth"},{"t":12,"value":1.15,"ease":"linear"}]}]`,
		"effect lane": `[{"op":"set_keyframes","clipId":"clipA","property":"fx1.exposure","keyframes":[{"t":0,"value":0,"ease":"linear"}]}]`,
		"audio":       `[{"op":"audio_preset","track":"A1","preset":"podcast"},{"op":"set_ducking","enabled":true,"voiceTrack":"A1","amountDb":12}]`,
		"volume clip": `[{"op":"set_volume","clipId":"music1","gainDb":-6}]`,
		"volume trk":  `[{"op":"set_volume","track":"A2","gainDb":-6}]`,
		"cut":         `[{"op":"split","clipId":"clipA","at":5},{"op":"trim","clipId":"clipB","sourceIn":4},{"op":"delete_clip","clipId":"clipA","ripple":true}]`,
		"misc":        `[{"op":"set_speed","clipId":"clipB","speed":0.5},{"op":"freeze_frame","clipId":"clipB","at":14,"duration":2},{"op":"add_marker","at":10,"label":"b-roll"},{"op":"set_canvas","aspect":"9:16"},{"op":"move_clip","clipId":"clipB","timelineStart":30,"track":"V1"}]`,
		"captions":    `[{"op":"set_caption_style","fontSizePct":6.5,"position":"bottom"}]`,
		"ripple":      `[{"op":"ripple_delete_range","startSeconds":3.55,"endSeconds":5.85},{"op":"ripple_delete_range","startSeconds":0.65,"endSeconds":1.85}]`,
	}
	for name, ops := range good {
		if err := v.Validate("studio", json.RawMessage(ops)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]string{
		"unknown op":       `[{"op":"make_cinematic"}]`,
		"unknown lumetri":  `[{"op":"grade","clipIds":"all","lumetri":{"highlights":-20}}]`,
		"out of range":     `[{"op":"set_speed","clipId":"c","speed":20}]`,
		"unknown look":     `[{"op":"apply_look","clipIds":"all","lookId":"sepia"}]`,
		"unknown wipe":     `[{"op":"set_transition","clipId":"c","type":"zoomBlur","durationSeconds":1}]`,
		"bad font":         `[{"op":"add_title","template":"title","lines":["x"],"start":0,"duration":3,"style":{"fontFamily":"Comic Sans"}}]`,
		"bad lane":         `[{"op":"set_keyframes","clipId":"c","property":"fx1.glow","keyframes":[{"t":0,"value":1,"ease":"linear"}]}]`,
		"volume both":      `[{"op":"set_volume","clipId":"c","track":"A1","gainDb":0}]`,
		"volume neither":   `[{"op":"set_volume","gainDb":0}]`,
		"empty trim":       `[{"op":"trim","clipId":"c"}]`,
		"empty captions":   `[{"op":"set_caption_style"}]`,
		"bad aspect":       `[{"op":"set_canvas","aspect":"21:9"}]`,
		"extra field":      `[{"op":"add_marker","at":1,"label":"x","color":"#fff000"}]`,
		"empty list":       `[]`,
		"bad clip id":      `[{"op":"split","clipId":"../x","at":1}]`,
		"captions not ops": `[{"op":"generate_captions"}]`,
		"ripple reversed":  `[{"op":"ripple_delete_range","startSeconds":6,"endSeconds":2}]`,
		"ripple empty":     `[{"op":"ripple_delete_range","startSeconds":4,"endSeconds":4}]`,
		"ripple negative":  `[{"op":"ripple_delete_range","startSeconds":-1,"endSeconds":2}]`,
		"ripple one end":   `[{"op":"ripple_delete_range","startSeconds":1}]`,
	}
	for name, ops := range bad {
		if err := v.Validate("studio", json.RawMessage(ops)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestStudioOpsInApplyEdits(t *testing.T) {
	v := NewOpsValidator()
	for _, td := range ToolsFor("studio", v) {
		if td.Name == ToolApplyEdits {
			if err := validateArgs(td.Parameters, `{"summary":"Cinematic grade","reason":"Because the digest shows it","ops":[{"op":"apply_look","clipIds":"all","lookId":"cinematic"}]}`); err != nil {
				t.Fatalf("apply_edits refuses a valid call: %v", err)
			}
			if err := validateArgs(td.Parameters, `{"summary":"x","reason":"Because the digest shows it","ops":[{"op":"apply_look","clipIds":"all","lookId":"sepia"}]}`); err == nil {
				t.Fatal("apply_edits accepts an invalid op")
			}
			return
		}
	}
	t.Fatal("apply_edits is not offered on studio")
}

// Byte identity with the UI's generated copy. Skipped without the sibling UI checkout.
func TestStudioOpsSchemaMatchesUI(t *testing.T) {
	dir := os.Getenv("MEDI_UI_OPS_SCHEMA_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "media-manipulator-ui", "lib", "assistant", "ops", "schema")
	}
	want, err := os.ReadFile(filepath.Join(dir, "studio.json"))
	if err != nil {
		t.Skipf("UI copy not found (%s): run `npm run export:ops` in media-manipulator-ui to check", dir)
	}
	got, err := os.ReadFile(filepath.Join("ops", "schema", "studio.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("internal/assistant/ops/schema/studio.json differs from the UI's lib/assistant/ops/schema/studio.json: run `npm run export:ops` in media-manipulator-ui")
	}
}

// Every embedded Darkroom recipe's op example passes the schema the model is held to.
func TestStudioRecipesMatchOpSchema(t *testing.T) {
	v := NewOpsValidator()
	k, err := NewEmbeddedKnowledge()
	if err != nil {
		t.Fatal(err)
	}
	fence := regexp.MustCompile("(?s)```json\\n(.*?)\\n```")
	n := 0
	for _, d := range k.Corpus().Docs {
		if !strings.HasPrefix(d.ID, "recipes/studio/") {
			continue
		}
		m := fence.FindStringSubmatch(d.Body)
		if m == nil {
			continue
		}
		var ex struct {
			Ops json.RawMessage `json:"ops"`
		}
		if err := json.Unmarshal([]byte(m[1]), &ex); err != nil {
			t.Errorf("%s: %v", d.ID, err)
			continue
		}
		if err := v.Validate("studio", ex.Ops); err != nil {
			t.Errorf("%s: %v", d.ID, err)
		}
		n++
	}
	if n < 20 {
		t.Fatalf("only %d studio recipes with ops checked", n)
	}
}

// MM122 decision 5: set_caption_words carries emphasis positions only (no
// retiming by Medi in v1), and set_caption_style takes the new looks and
// animations.
func TestStudioOpsSchemaCaptionWordsMM122(t *testing.T) {
	v := NewOpsValidator()
	for name, ops := range map[string]string{
		"emphasis":   `[{"op":"set_caption_words","cueId":"c1","emphasis":[3,4]}]`,
		"clear":      `[{"op":"set_caption_words","cueId":"c1","emphasis":[]}]`,
		"new look":   `[{"op":"set_caption_style","look":"bounce_kids"}]`,
		"new anim":   `[{"op":"set_caption_style","animation":"typewriter","animationStrength":0.4}]`,
		"glow night": `[{"op":"set_caption_style","look":"glow_night","animation":"glow"}]`,
	} {
		if err := v.Validate("studio", json.RawMessage(ops)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, ops := range map[string]string{
		"retime":       `[{"op":"set_caption_words","cueId":"c1","emphasis":[1],"startSeconds":1}]`,
		"no cue":       `[{"op":"set_caption_words","emphasis":[1]}]`,
		"bad index":    `[{"op":"set_caption_words","cueId":"c1","emphasis":[64]}]`,
		"bad cue id":   `[{"op":"set_caption_words","cueId":"../x","emphasis":[1]}]`,
		"unknown anim": `[{"op":"set_caption_style","animation":"wobble"}]`,
	} {
		if err := v.Validate("studio", json.RawMessage(ops)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// MM198: ripple_delete_range validates; a reversed, empty or negative range is
// refused before the tool call reaches the browser, with a reason the model reads.
func TestStudioRippleDeleteRangeOp(t *testing.T) {
	v := NewOpsValidator()
	if err := v.Validate("studio", json.RawMessage(`[{"op":"ripple_delete_range","startSeconds":2,"endSeconds":4.5,"reason":"long pause"}]`)); err != nil {
		t.Fatalf("valid range refused: %v", err)
	}
	err := v.Validate("studio", json.RawMessage(`[{"op":"add_marker","at":1,"label":"x"},{"op":"ripple_delete_range","startSeconds":6,"endSeconds":2}]`))
	if err == nil || !strings.Contains(err.Error(), "ops[1]: ripple_delete_range needs endSeconds after startSeconds") {
		t.Fatalf("reversed range: got %v", err)
	}
	if err := v.Validate("studio", json.RawMessage(`[{"op":"ripple_delete_range","startSeconds":-0.5,"endSeconds":2}]`)); err == nil {
		t.Fatal("negative start accepted")
	}
	if err := v.Validate("studio", json.RawMessage(`[{"op":"ripple_delete_range","startSeconds":1,"endSeconds":90000}]`)); err == nil {
		t.Fatal("end past 24 h accepted")
	}
	// The same rule reaches the model through apply_edits.
	for _, td := range ToolsFor("studio", v) {
		if td.Name != ToolApplyEdits {
			continue
		}
		call := ToolCall{ID: "c1", Name: ToolApplyEdits, Arguments: `{"summary":"Tighten","reason":"Because the digest shows it","ops":[{"op":"ripple_delete_range","startSeconds":5,"endSeconds":1}]}`}
		if _, err := validateClientCall(call, "studio", ToolsFor("studio", v), v, nil, nil); err == nil || !strings.Contains(err.Error(), "endSeconds after startSeconds") {
			t.Fatalf("apply_edits with a reversed range: got %v", err)
		}
		return
	}
	t.Fatal("apply_edits is not offered on studio")
}

// MM210 decision 1: add_clip validates on the server the way the UI's Zod
// schema does (the embedded file is its byte copy): an asset id from the
// digest's bin list, an optional track, start and in/out points; a reversed
// range, an unknown field or a path-like id is refused before streaming.
func TestStudioAddClipOp(t *testing.T) {
	v := NewOpsValidator()
	for name, ops := range map[string]string{
		"bare":     `[{"op":"add_clip","assetId":"beach"}]`,
		"placed":   `[{"op":"add_clip","assetId":"beach","track":"V1","start":3,"sourceIn":1,"sourceOut":4,"reason":"the best wave"}]`,
		"in only":  `[{"op":"add_clip","assetId":"song","track":"A2","sourceIn":30}]`,
		"assemble": `[{"op":"add_clip","assetId":"a1"},{"op":"add_clip","assetId":"a2"},{"op":"add_clip","assetId":"a3"},{"op":"add_title","template":"title","lines":["Summer"],"start":0,"duration":3}]`,
	} {
		if err := v.Validate("studio", json.RawMessage(ops)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, ops := range map[string]string{
		"no asset":      `[{"op":"add_clip"}]`,
		"path id":       `[{"op":"add_clip","assetId":"../etc"}]`,
		"url field":     `[{"op":"add_clip","assetId":"beach","url":"https://example.com/a.mp4"}]`,
		"negative":      `[{"op":"add_clip","assetId":"beach","start":-2}]`,
		"past 24 h":     `[{"op":"add_clip","assetId":"beach","start":90000}]`,
		"empty track":   `[{"op":"add_clip","assetId":"beach","track":""}]`,
		"stock request": `[{"op":"add_stock","query":"upbeat music"}]`,
	} {
		if err := v.Validate("studio", json.RawMessage(ops)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	err := v.Validate("studio", json.RawMessage(`[{"op":"add_marker","at":1,"label":"x"},{"op":"add_clip","assetId":"beach","sourceIn":6,"sourceOut":2}]`))
	if err == nil || !strings.Contains(err.Error(), "ops[1]: add_clip needs sourceOut after sourceIn") {
		t.Fatalf("reversed in/out: got %v", err)
	}
	if err := v.Validate("studio", json.RawMessage(`[{"op":"add_clip","assetId":"beach","sourceIn":3,"sourceOut":3}]`)); err == nil {
		t.Fatal("empty in/out accepted")
	}
	// The same rule reaches the model through apply_edits.
	call := ToolCall{ID: "c1", Name: ToolApplyEdits, Arguments: `{"summary":"Assemble","reason":"You asked for a cut","ops":[{"op":"add_clip","assetId":"beach","sourceIn":9,"sourceOut":1}]}`}
	if _, err := validateClientCall(call, "studio", ToolsFor("studio", v), v, nil, nil); err == nil || !strings.Contains(err.Error(), "sourceOut after sourceIn") {
		t.Fatalf("apply_edits with a reversed add_clip: got %v", err)
	}
}
