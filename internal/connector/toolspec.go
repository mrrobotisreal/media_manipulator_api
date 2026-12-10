package connector

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// The connector's tool list (MM209 decision 1): tools grouped by what a person
// would ask for, each edit tool carrying exactly one studio op (Medi's
// operations schema, internal/assistant/ops/schema/studio.json, a byte copy of
// the UI's). An edit tool's input schema is GENERATED from that op's schema at
// start-up (buildEditTools), so the two cannot drift; TestToolListMatchesOpSchema
// fails when the schema gains an op that no tool carries.

// Tool groups (the connector_call analytics `group`, a closed vocabulary).
const (
	GroupRead   = "read"
	GroupCut    = "cut"
	GroupLook   = "look"
	GroupFrame  = "frame"
	GroupText   = "text"
	GroupTime   = "time"
	GroupSound  = "sound"
	GroupMarker = "marker"
	GroupPlan   = "plan"
	GroupBuild  = "build"
)

// ToolGroups lists the groups in the order tools/list shows them.
func ToolGroups() []string {
	return []string{GroupRead, GroupCut, GroupLook, GroupFrame, GroupText, GroupTime, GroupSound, GroupMarker, GroupPlan, GroupBuild}
}

// Read and plan tools (no op).
const (
	ToolGetTranscript = "get_transcript"
	ToolProposePlan   = "propose_plan"
)

// toolSpec is one edit tool: a fixed name, group, title and description (MM208
// decision 9: descriptions are fixed strings) and the one op it carries.
type toolSpec struct {
	Name, Group, Title, Description string
	// Op is the studio op every item of `edits` becomes.
	Op string
	// Removes: the tool takes content off the timeline (destructiveHint true,
	// so an AI app may ask the user first; Claude's directory checklist wants
	// it on tools that delete). Every edit, these included, is one undo step.
	Removes bool
	// Idempotent: the same call twice leaves the project as one call did.
	Idempotent bool
}

// editTools is the edit half of the list. Order is tools/list order (the
// specification asks for a deterministic one). An entry whose op is not in the
// schema is skipped (add_clip arrives with MM210).
var editTools = []toolSpec{
	{Name: "split", Group: GroupCut, Op: "split", Title: "Split clips",
		Description: "Cut clips in two at a timeline time (seconds). Each item names a clipId from get_project and the time `at`; the right-hand piece gets a new id (call get_project again to see it)."},
	{Name: "trim", Group: GroupCut, Op: "trim", Title: "Trim clips",
		Description: "Set clips' in and out points in their source media (seconds from the start of the source file). The clip keeps its start on the timeline."},
	{Name: "move_clip", Group: GroupCut, Op: "move_clip", Title: "Move clips", Idempotent: true,
		Description: "Move clips to a new start time (seconds), optionally onto another track of the same kind (V1, V2… or A1, A2…). A clip lands in the nearest free slot."},
	{Name: "delete_clip", Group: GroupCut, Op: "delete_clip", Title: "Delete clips from the timeline", Removes: true,
		Description: "Take clips off the timeline (the media stays in the project's media bin). ripple: true closes the gap on the clip's track. Ask the user before deleting what they did not ask to remove."},
	{Name: "cut_range", Group: GroupCut, Op: "ripple_delete_range", Title: "Cut a time range out of every track", Removes: true,
		Description: "Cut the timeline from startSeconds to endSeconds out of every track and close the gap: later clips, captions and markers move left. Use it to remove a pause or a stretch of speech (times from get_transcript). For several ranges send one item per range, latest first. A locked track in the way refuses the whole cut."},
	{Name: "grade", Group: GroupLook, Op: "grade", Title: "Colour-grade clips", Idempotent: true,
		Description: "Set the colour grade of clips (clipIds, or \"all\" for every video and image clip): exposure in stops, contrast and saturation 1 = neutral, temperature and tint -100 to 100, vibrance."},
	{Name: "apply_look", Group: GroupLook, Op: "apply_look", Title: "Apply a look to clips", Idempotent: true,
		Description: "Apply a named look (cinematic, teal-orange, noir, golden-hour…) to clips, replacing an earlier look; intensity 0 to 1 mixes it from neutral (default 1)."},
	{Name: "set_transition", Group: GroupLook, Op: "set_transition", Title: "Set clip transitions", Idempotent: true,
		Description: "Add or change the entrance transition of clips from the clip before them on the same track (cross dissolve, dips, wipes, pushes, slides), with its length in seconds."},
	{Name: "set_transform", Group: GroupFrame, Op: "set_transform", Title: "Position, scale or rotate clips", Idempotent: true,
		Description: "Position, scale or rotate clips in the frame: x and y are offsets of the clip's centre from the frame centre as fractions of the frame (y down), scale 1 = fit, rotation in degrees."},
	{Name: "set_keyframes", Group: GroupFrame, Op: "set_keyframes", Title: "Animate clip properties", Idempotent: true,
		Description: "Replace one property's keyframes on a clip (t = seconds from the clip's start): a slow zoom on scale or position, fades on opacity or volume, or a Lumetri parameter over time."},
	{Name: "set_canvas", Group: GroupFrame, Op: "set_canvas", Title: "Change the frame shape", Idempotent: true,
		Description: "Change the project's frame shape: 16:9 landscape, 9:16 vertical, 1:1 square or 4:5 portrait."},
	{Name: "add_title", Group: GroupText, Op: "add_title", Title: "Add titles",
		Description: "Add designed title clips on the top video track: lowerThird (name and role, lower left), title (a centred card), endCard, or caption (one line at the bottom), with up to four lines, a start time and a duration in seconds, and optional style and animation."},
	{Name: "set_caption_style", Group: GroupText, Op: "set_caption_style", Title: "Style the captions", Idempotent: true,
		Description: "Restyle the project's captions (they must exist: if get_transcript finds none, ask the user to press Generate captions in Darkroom). look applies a named caption look first; the other fields adjust it. Styling shows when captions are burned in."},
	{Name: "set_caption_words", Group: GroupText, Op: "set_caption_words", Title: "Emphasise caption words", Idempotent: true,
		Description: "Colour chosen words of one word-timed caption cue (cue ids and word positions from get_transcript) in the caption highlight colour. The list replaces the cue's emphasis; an empty list clears it. Premium and Pro only."},
	{Name: "set_speed", Group: GroupTime, Op: "set_speed", Title: "Change clip speed", Idempotent: true,
		Description: "Change clips' playback rate (0.5 = half speed, 2 = double). Later clips on the track are not moved."},
	{Name: "freeze_frame", Group: GroupTime, Op: "freeze_frame", Title: "Add a freeze frame",
		Description: "Insert a held frame of a video clip at timeline time `at`, right after the clip, for a duration in seconds."},
	{Name: "audio_preset", Group: GroupSound, Op: "audio_preset", Title: "Apply an audio preset to a track", Idempotent: true,
		Description: "Apply a track EQ and compressor preset (voiceClarity, podcast or musicBed) to an audio track (A1, A2…)."},
	{Name: "set_volume", Group: GroupSound, Op: "set_volume", Title: "Set clip or track volume", Idempotent: true,
		Description: "Set the gain of one clip (clipId) or one whole track (track) in dB: 0 = unchanged, at most +6, down to -60."},
	{Name: "set_ducking", Group: GroupSound, Op: "set_ducking", Title: "Duck music under the voice", Idempotent: true,
		Description: "Turn automatic music ducking under the voice track on or off (amount in dB, attack and release in milliseconds)."},
	{Name: "add_marker", Group: GroupMarker, Op: "add_marker", Title: "Add timeline markers",
		Description: "Drop named markers on the timeline at times in seconds."},
	{Name: "add_clip", Group: GroupBuild, Op: "add_clip", Title: "Put media from the bin on the timeline",
		Description: "Put a file from the project's media bin (assetId from get_project) on the timeline: a track, a start time in seconds, and optional in and out points in the source. It follows the rules of a drag from the bin. Only media already in the bin can be used."},
}

// builtTool is an edit tool with its generated input schema.
type builtTool struct {
	spec  toolSpec
	input map[string]any
}

// summaryMaxChars is the undo label's own cap (applyAssistantOps keeps 60).
const summaryMaxChars = 60

// buildEditTools generates each edit tool's input schema from the studio op
// schema: {edits: [<the op's own object schema without "op">, 1..MaxOpsPerCall],
// summary?}, with only the $defs the op uses. It returns the tools whose op
// the schema has, and the schema's ops that no tool carries (the drift test
// requires none).
func buildEditTools(raw []byte) ([]builtTool, []string, error) {
	var sch struct {
		Defs  map[string]any `json:"$defs"`
		Items struct {
			AnyOf []map[string]any `json:"anyOf"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		return nil, nil, fmt.Errorf("studio op schema: %w", err)
	}
	byOp := map[string]map[string]any{}
	for _, item := range sch.Items.AnyOf {
		name := opConst(item)
		if name == "" {
			return nil, nil, fmt.Errorf("studio op schema: an item has no op const")
		}
		byOp[name] = item
	}
	carried := map[string]bool{}
	var out []builtTool
	for _, spec := range editTools {
		item, ok := byOp[spec.Op]
		if !ok {
			continue
		}
		carried[spec.Op] = true
		args := stripOp(item)
		defs := map[string]any{}
		collectDefs(args, sch.Defs, defs)
		input := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"edits": map[string]any{
					"type": "array", "minItems": 1, "maxItems": MaxOpsPerCall, "items": args,
					"description": fmt.Sprintf("One to %d %s edits, applied together as one step the user can undo.", MaxOpsPerCall, spec.Op),
				},
				"summary": map[string]any{
					"type": "string", "minLength": 1, "maxLength": summaryMaxChars,
					"description": "A short label for this step in the user's undo history, e.g. \"Tighten the intro\".",
				},
			},
			"required":             []any{"edits"},
			"additionalProperties": false,
		}
		if len(defs) > 0 {
			input["$defs"] = defs
		}
		out = append(out, builtTool{spec: spec, input: input})
	}
	var unmapped []string
	for name := range byOp {
		if !carried[name] {
			unmapped = append(unmapped, name)
		}
	}
	sort.Strings(unmapped)
	return out, unmapped, nil
}

func opConst(item map[string]any) string {
	props, _ := item["properties"].(map[string]any)
	op, _ := props["op"].(map[string]any)
	s, _ := op["const"].(string)
	return s
}

// stripOp returns a deep copy of an op's object schema without the "op"
// property (the tool adds it).
func stripOp(item map[string]any) map[string]any {
	cp := deepCopy(item).(map[string]any)
	if props, ok := cp["properties"].(map[string]any); ok {
		delete(props, "op")
	}
	if req, ok := cp["required"].([]any); ok {
		kept := make([]any, 0, len(req))
		for _, r := range req {
			if r != "op" {
				kept = append(kept, r)
			}
		}
		cp["required"] = kept
	}
	return cp
}

func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[k] = deepCopy(x)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, x := range t {
			s[i] = deepCopy(x)
		}
		return s
	}
	return v
}

// collectDefs copies every $def v refers to (transitively) into out.
func collectDefs(v any, all map[string]any, out map[string]any) {
	switch t := v.(type) {
	case map[string]any:
		if ref, ok := t["$ref"].(string); ok {
			if name, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
				if _, seen := out[name]; !seen {
					if d, ok := all[name]; ok {
						out[name] = deepCopy(d)
						collectDefs(d, all, out)
					}
				}
			}
		}
		for _, x := range t {
			collectDefs(x, all, out)
		}
	case []any:
		for _, x := range t {
			collectDefs(x, all, out)
		}
	}
}

// editOps turns an edit tool's items into the op list (each item gains its
// "op"), refusing more than MaxOpsPerCall.
func editOps(op string, edits []json.RawMessage) (json.RawMessage, error) {
	if len(edits) == 0 {
		return nil, fmt.Errorf("an edit needs at least one item in edits")
	}
	if len(edits) > MaxOpsPerCall {
		return nil, ErrTooManyOps
	}
	opName, _ := json.Marshal(op)
	list := make([]map[string]json.RawMessage, 0, len(edits))
	for i, e := range edits {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(e, &m); err != nil || m == nil {
			return nil, fmt.Errorf("edits[%d] is not an object", i)
		}
		m["op"] = opName
		list = append(list, m)
	}
	return json.Marshal(list)
}

// defaultSummary is the undo label when the app gave none: the tool's title
// and how many edits.
func defaultSummary(spec toolSpec, n int) string {
	if n == 1 {
		return spec.Title
	}
	return fmt.Sprintf("%s (%d)", spec.Title, n)
}

