package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM210: "Build it" runs a Darkroom plan one step at a time. Each step is a
// message with buildStep {index, total}; the server tells the model which step
// it is, holds it to ONE apply_edits call, and its editResult continuation may
// only confirm in words (each step stays one undo step).

const studioTestSchema = `{"type":"array","minItems":1,"items":{"type":"object","properties":{"op":{"type":"string"}},"required":["op"]}}`

func studioEnv(t *testing.T, rounds ...round) *env {
	v := newEnv(t, rounds...)
	v.e.Ops = NewOpsValidatorFrom(map[string][]byte{"studio": []byte(studioTestSchema)})
	return v
}

func buildMsg(text string, i, n int) ChatBody {
	b := studioMsg(text)
	b.BuildStep = &BuildStep{Index: i, Total: n}
	return b
}

const addClipOps = `{"summary":"Beach intro","reason":"Step 1 of the plan","ops":[{"op":"add_clip","assetId":"beach","sourceIn":0,"sourceOut":7}]}`

func TestBuildStepBodyValidation(t *testing.T) {
	ok := buildMsg("Place the beach clip", 2, 3)
	if _, _, err := ok.Validate(1 << 20); err != nil {
		t.Fatalf("valid build step refused: %v", err)
	}
	for name, mut := range map[string]func(*ChatBody){
		"guide":         func(b *ChatBody) { b.Surface = "guide"; b.Context = nil },
		"photo":         func(b *ChatBody) { b.Surface = "photo" },
		"with plan":     func(b *ChatBody) { b.Plan = true },
		"index 0":       func(b *ChatBody) { b.BuildStep.Index = 0 },
		"index > total": func(b *ChatBody) { b.BuildStep.Index = 4 },
		"too long":      func(b *ChatBody) { b.BuildStep = &BuildStep{Index: 1, Total: MaxBuildSteps + 1} },
	} {
		b := buildMsg("x", 1, 3)
		mut(&b)
		if _, _, err := b.Validate(1 << 20); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBuildStepPromptLines(t *testing.T) {
	step := VolatileBlock(LiveContext{Surface: SurfaceStudio, BuildStep: &BuildStep{Index: 2, Total: 4}}).Text
	for _, want := range []string{"step 2 of 4", "ONE apply_edits call", "Do not ask questions", "the build stops there"} {
		if !strings.Contains(step, want) {
			t.Errorf("build step block lacks %q:\n%s", want, step)
		}
	}
	plan := VolatileBlock(LiveContext{Surface: SurfaceStudio, Plan: true}).Text
	for _, want := range []string{"one line per step", "add_clip", "Apply nothing now", "Build it"} {
		if !strings.Contains(plan, want) {
			t.Errorf("studio plan block lacks %q:\n%s", want, plan)
		}
	}
	if photo := VolatileBlock(LiveContext{Surface: SurfacePhoto, Plan: true}).Text; strings.Contains(photo, "Build it") || !strings.Contains(photo, "apply only the first step") {
		t.Errorf("photo plans are unchanged:\n%s", photo)
	}
	if none := VolatileBlock(LiveContext{Surface: SurfaceStudio}).Text; strings.Contains(none, "Build it") {
		t.Error("an ordinary studio message mentions Build it")
	}
	intro := surfaceIntro[SurfaceStudio]
	for _, want := range []string{"add_clip", "media bin", "no music library", "never pretend"} {
		if !strings.Contains(intro, want) {
			t.Errorf("studio capsule lacks %q", want)
		}
	}
}

func TestBuildStepOneEditCall(t *testing.T) {
	two := []ToolCall{call("e1", ToolApplyEdits, addClipOps), call("e2", ToolApplyEdits, addClipOps)}
	v := studioEnv(t, round{calls: two}, round{calls: []ToolCall{call("e3", ToolApplyEdits, addClipOps)}})
	v.run(v.turn(buildMsg("Place the beach clip", 1, 3), "user-1"), nil)
	var edits int
	for _, ev := range v.em.events {
		if ev["type"] == "edits" {
			edits++
		}
	}
	if edits != 1 {
		t.Fatalf("edits events = %d (%v)", edits, v.em.types())
	}
	reqs := v.p.requests() // the step, its one retry, then the conversation title
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want the step and its retry", len(reqs))
	}
	retry := reqs[1].Messages
	if last := retry[len(retry)-1]; !strings.Contains(last.Text, "ONE apply_edits call") {
		t.Fatalf("the retry tells the model why: %+v", last)
	}
	// An ordinary studio message may still send two edit calls in one round.
	w := studioEnv(t, round{calls: two})
	w.run(w.turn(studioMsg("two things"), "user-1"), nil)
	n := 0
	for _, ev := range w.em.events {
		if ev["type"] == "edits" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("plain message edits = %d", n)
	}
}

func TestBuildStepContinuationConfirmsOnly(t *testing.T) {
	v := studioEnv(t, round{calls: []ToolCall{call("e1", ToolApplyEdits, addClipOps)}}, round{deltas: []string{"title"}}, round{deltas: []string{"Placed."}})
	v.run(v.turn(buildMsg("Place the beach clip", 1, 2), "user-1"), nil)
	meta := v.em.events[0]
	convID, turnID := meta["conversationId"].(string), meta["turnId"].(string)
	conv, _ := v.st.GetAssistantConversation(context.Background(), convID, "user-1")
	prep, err := v.e.PrepareEditResult(context.Background(), conv, turnID, "e1")
	if err != nil {
		t.Fatal(err)
	}
	v.em = &recEmitter{}
	body := ChatBody{Surface: "studio", Locale: "en-US", ConversationID: convID, TurnID: turnID,
		EditResult: &EditResult{CallID: "e1", Applied: true}, BuildStep: &BuildStep{Index: 1, Total: 2}}
	v.run(&Turn{Body: body, UserID: "user-1", Conversation: conv}, prep)
	last := v.p.requests()[len(v.p.requests())-1]
	for _, td := range last.Tools {
		if td.Name == ToolApplyEdits {
			t.Fatal("a build step's continuation offers apply_edits")
		}
	}
	if got := strings.Join(v.em.types(), ","); got != "meta,delta,usage,done" {
		t.Fatalf("continuation events = %s", got)
	}
}

// MM210 (free build steps): the build price applies only to a step whose
// conversation holds a plan, and at most MaxBuildSteps steps after it.
func TestBuildStepCovered(t *testing.T) {
	user := func(c string) telemetry.AssistantMessage {
		return telemetry.AssistantMessage{Role: "user", Content: json.RawMessage(c)}
	}
	asst := telemetry.AssistantMessage{Role: "assistant", Content: json.RawMessage(`{"text":"ok"}`)}
	plan, step, plain := user(`{"text":"cut","plan":true}`), user(`{"text":"Do step 1","buildStep":true}`), user(`{"text":"hi"}`)
	cases := []struct {
		name string
		msgs []telemetry.AssistantMessage
		want bool
	}{
		{"empty", nil, false},
		{"no plan", []telemetry.AssistantMessage{plain, asst, step, asst}, false},
		{"plan then steps", []telemetry.AssistantMessage{plain, asst, plan, asst, step, asst, step, asst}, true},
		{"plan then a plain message", []telemetry.AssistantMessage{plan, asst, plain, asst}, true},
		{"bad content is skipped", []telemetry.AssistantMessage{plan, user(`not json`), asst}, true},
	}
	for _, c := range cases {
		if got := BuildStepCovered(c.msgs); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	many := []telemetry.AssistantMessage{plan}
	for i := 0; i < MaxBuildSteps; i++ {
		many = append(many, step, asst)
	}
	if BuildStepCovered(many) {
		t.Error("more than MaxBuildSteps steps after one plan must not stay free")
	}
	if !BuildStepCovered(many[:len(many)-2]) {
		t.Error("MaxBuildSteps-1 steps after a plan are still covered")
	}
}

// The build step's user message is stored with buildStep:true, so the next
// step can find its plan.
func TestBuildStepStoredFlag(t *testing.T) {
	v := studioEnv(t, round{deltas: []string{"placed"}})
	v.run(v.turn(buildMsg("Do step 1: place the beach clip", 1, 3), "user-1"), nil)
	for _, msgs := range v.st.msgs {
		for _, m := range msgs {
			if m.Role == "user" && strings.Contains(string(m.Content), `"buildStep":true`) {
				return
			}
		}
	}
	t.Fatal("no user message stored with buildStep:true")
}
