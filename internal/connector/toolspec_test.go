package connector

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
)

func studioSchema(t *testing.T) []byte {
	t.Helper()
	raw := assistant.NewOpsValidator().Schema(assistant.SurfaceStudio)
	if len(raw) == 0 {
		t.Fatal("no studio op schema embedded")
	}
	return raw
}

// Acceptance 2: the tool list is generated from the operations schema, and
// this test fails when they differ (an op no tool carries, a tool whose op is
// gone, or a tool schema that is not the op's own).
func TestToolListMatchesOpSchema(t *testing.T) {
	raw := studioSchema(t)
	built, unmapped, err := buildEditTools(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(unmapped) > 0 {
		t.Fatalf("studio ops with no connector tool: %v (add each to editTools in toolspec.go with its group)", unmapped)
	}
	var sch struct {
		Items struct {
			AnyOf []map[string]any `json:"anyOf"`
		} `json:"items"`
		MaxItems int `json:"maxItems"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatal(err)
	}
	if sch.MaxItems != MaxOpsPerCall {
		t.Fatalf("schema maxItems %d != MaxOpsPerCall %d", sch.MaxItems, MaxOpsPerCall)
	}
	byOp := map[string]map[string]any{}
	for _, it := range sch.Items.AnyOf {
		byOp[opConst(it)] = it
	}
	if len(built) != len(byOp) {
		t.Fatalf("%d edit tools for %d ops", len(built), len(byOp))
	}
	for _, spec := range editTools {
		if _, ok := byOp[spec.Op]; !ok {
			t.Errorf("tool %s carries op %q, which the schema does not have (MM210's add_clip is the only one allowed to be missing, and it is now on main)", spec.Name, spec.Op)
		}
	}
	names := map[string]bool{ToolGetProject: true, ToolGetTranscript: true, ToolProposePlan: true}
	groups := map[string]bool{}
	for _, g := range ToolGroups() {
		groups[g] = true
	}
	for _, b := range built {
		if names[b.spec.Name] {
			t.Errorf("tool name %q twice", b.spec.Name)
		}
		names[b.spec.Name] = true
		if !groups[b.spec.Group] {
			t.Errorf("%s: unknown group %q", b.spec.Name, b.spec.Group)
		}
		// The items schema IS the op's schema minus "op": same properties, same rules.
		items := b.input["properties"].(map[string]any)["edits"].(map[string]any)["items"].(map[string]any)
		want := stripOp(byOp[b.spec.Op])
		gotJSON, _ := json.Marshal(items)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("%s: items schema drifted from op %s", b.spec.Name, b.spec.Op)
		}
		if strings.Contains(string(gotJSON), `"op"`) {
			t.Errorf("%s: items still name op", b.spec.Name)
		}
		// Every $ref resolves inside the tool's own schema.
		whole, _ := json.Marshal(b.input)
		defs, _ := b.input["$defs"].(map[string]any)
		for _, part := range strings.Split(string(whole), `"$ref":"#/$defs/`)[1:] {
			name := part[:strings.IndexByte(part, '"')]
			if _, ok := defs[name]; !ok {
				t.Errorf("%s: $ref %s has no $def", b.spec.Name, name)
			}
		}
	}
}

// The limits read on 2026-12-10 (MCP 2026-07-28 tools; Claude's directory
// checklist; Claude Code's description limits): names 1-64 of [A-Za-z0-9_],
// a title on every tool, descriptions well under 1,024 characters (Claude Code
// cuts at 4,096), a deterministic order, and the whole list a few dozen tools.
func TestToolDefinitionsFitTheAppLimits(t *testing.T) {
	built, _, err := buildEditTools(studioSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defs := connectorToolDefs(built)
	if len(defs) < 20 || len(defs) > 40 {
		t.Fatalf("%d tools; Grok and the ticket ask for about 20, the apps handle a few dozen", len(defs))
	}
	for _, d := range defs {
		if len(d.Name) == 0 || len(d.Name) > 64 || strings.Trim(d.Name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
			t.Errorf("tool name %q breaks the 1-64 [a-z0-9_] rule", d.Name)
		}
		if d.Title == "" || d.Annotations == nil {
			t.Errorf("%s: a title and annotations are required (Claude's review checklist, OpenAI's reference)", d.Name)
		}
		if n := utf8.RuneCountInString(d.Description); n < 40 || n > 1024 {
			t.Errorf("%s: description is %d characters", d.Name, n)
		}
		if d.Annotations != nil && (d.Annotations.OpenWorldHint == nil || *d.Annotations.OpenWorldHint) {
			t.Errorf("%s: openWorldHint must be set false (it acts only on this project)", d.Name)
		}
		if d.Annotations != nil && !d.Annotations.ReadOnlyHint && d.Annotations.DestructiveHint == nil {
			t.Errorf("%s: an edit tool must set destructiveHint explicitly", d.Name)
		}
	}
	if utf8.RuneCountInString(serverInstructions) > 4096 {
		t.Errorf("server instructions are %d characters (Claude Code cuts at 4,096)", utf8.RuneCountInString(serverInstructions))
	}
	again := connectorToolDefs(built)
	for i := range defs {
		if defs[i].Name != again[i].Name {
			t.Fatal("tool order is not deterministic")
		}
	}
}

// Acceptance 2: each tool builds valid operations (one sample per tool, checked
// by the same validator Medi uses), and a call over 24 operations is refused.
func TestEachToolBuildsValidOps(t *testing.T) {
	v := assistant.NewOpsValidator()
	built, _, err := buildEditTools(studioSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	samples := map[string]string{
		"split":             `{"clipId":"c1","at":2}`,
		"trim":              `{"clipId":"c1","sourceIn":1}`,
		"move_clip":         `{"clipId":"c1","timelineStart":4,"track":"V2"}`,
		"delete_clip":       `{"clipId":"c1","ripple":true}`,
		"cut_range":         `{"startSeconds":1,"endSeconds":2.5}`,
		"grade":             `{"clipIds":"all","lumetri":{"exposure":0.3}}`,
		"apply_look":        `{"clipIds":["c1"],"lookId":"cinematic"}`,
		"set_transition":    `{"clipId":"c2","type":"crossDissolve","durationSeconds":0.5}`,
		"set_transform":     `{"clipId":"c1","scale":1.2}`,
		"set_keyframes":     `{"clipId":"c1","property":"scale","keyframes":[{"t":0,"value":1,"ease":"linear"},{"t":3,"value":1.1,"ease":"easeOut"}]}`,
		"set_canvas":        `{"aspect":"9:16"}`,
		"add_title":         `{"template":"lowerThird","lines":["Ada","Engineer"],"start":1,"duration":4}`,
		"set_caption_style": `{"look":"bold_pop"}`,
		"set_caption_words": `{"cueId":"q1","emphasis":[0,2]}`,
		"set_speed":         `{"clipId":"c1","speed":0.5}`,
		"freeze_frame":      `{"clipId":"c1","at":3,"duration":1}`,
		"audio_preset":      `{"track":"A1","preset":"voiceClarity"}`,
		"set_volume":        `{"track":"A2","gainDb":-12}`,
		"set_ducking":       `{"enabled":true,"amountDb":9}`,
		"add_marker":        `{"at":5,"label":"Chorus"}`,
		"add_clip":          `{"assetId":"a1","track":"V1","start":0}`,
	}
	for _, b := range built {
		s, ok := samples[b.spec.Name]
		if !ok {
			t.Errorf("%s has no sample here", b.spec.Name)
			continue
		}
		ops, err := editOps(b.spec.Op, []json.RawMessage{json.RawMessage(s)})
		if err != nil {
			t.Fatalf("%s: %v", b.spec.Name, err)
		}
		if err := v.Validate(assistant.SurfaceStudio, ops); err != nil {
			t.Errorf("%s builds an invalid op list %s: %v", b.spec.Name, ops, err)
		}
		if !strings.Contains(string(ops), `"op":"`+b.spec.Op+`"`) {
			t.Errorf("%s did not stamp op %s: %s", b.spec.Name, b.spec.Op, ops)
		}
		// The app cannot smuggle another op in: "op" is overwritten.
		forged, _ := editOps(b.spec.Op, []json.RawMessage{json.RawMessage(strings.Replace(s, "{", `{"op":"set_canvas",`, 1))})
		if !strings.Contains(string(forged), `"op":"`+b.spec.Op+`"`) || (b.spec.Op != "set_canvas" && strings.Contains(string(forged), `"op":"set_canvas"`)) {
			t.Errorf("%s: an item's own op survived: %s", b.spec.Name, forged)
		}
	}
	many := make([]json.RawMessage, MaxOpsPerCall+1)
	for i := range many {
		many[i] = json.RawMessage(`{"at":1,"label":"x"}`)
	}
	if _, err := editOps("add_marker", many); !errors.Is(err, ErrTooManyOps) {
		t.Fatalf("%d edits = %v, want ErrTooManyOps", len(many), err)
	}
	if _, err := editOps("add_marker", many[:MaxOpsPerCall]); err != nil {
		t.Fatalf("%d edits refused: %v", MaxOpsPerCall, err)
	}
}
